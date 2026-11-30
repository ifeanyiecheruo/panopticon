// Package syncer runs the background per-phone clip sync loop: polling
// GET /api/clips?since=<cursor>, downloading new clip files + thumbnails
// into the local archive, and advancing the sync cursor only after each
// clip is safely persisted (crash-safe, idempotent on filename) — per
// docs/design/components/controller-sync.md and the old prototype's SyncService lesson
// (panopticon-prototype/ARCHITECTURE.md).
//
// One phone being slow or unreachable must never wedge the others: each
// paired phone gets its own goroutine and its own timeouts (via phoneapi),
// so a dead phone just sits there failing quietly on its own schedule.
package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"panopticon-controller/internal/appdirs"
	"panopticon-controller/internal/dbstore"
	"panopticon-controller/internal/phoneaddr"
	"panopticon-controller/internal/phoneapi"
)

// AOISuffix names a segment's area-of-interest sidecar, <filename>.aoi.json
// beside <filename> in the phone's archive directory, as the thumbnail is
// <filename>.jpg. It holds {"l","t","r","b"} in the recorded frame's 0..1
// coordinates, and exists only for a segment that began with an area of
// interest - no sidecar means play it unadjusted.
const AOISuffix = ".aoi.json"

// Manager supervises one sync goroutine per paired phone, starting/stopping
// them as phones are added/removed, without needing a restart.
type Manager struct {
	store    *dbstore.Store
	dirs     appdirs.Dirs
	interval time.Duration
	gapMs    int64 // segments this close (createdAtMs - prev.endMs) join one clip
	// probeInterval is how often each phone's purged clips are checked for
	// eviction - see probeEvictions.
	probeInterval time.Duration
	// addressCheckInterval is how often a phone answering at a dearer address
	// than it has (Tailscale, after a LAN blip) is checked at its cheaper ones
	// - see phoneaddr.Improve. Addresses change rarely, so not often.
	addressCheckInterval time.Duration

	mu       sync.Mutex
	cancels  map[string]context.CancelFunc // phoneID -> stop this phone's goroutine
	rootCtx  context.Context
	rootStop context.CancelFunc
	wg       sync.WaitGroup
}

// NewManager builds a Manager. interval is how often each phone is polled;
// gapMs is the contiguity threshold for grouping downloaded segments into
// clips (see dbstore.GroupingGapMs); probeInterval is how often each phone's
// purged clips are probed for eviction. All are constructor arguments so
// they're easy to tune without touching the loop logic.
func NewManager(store *dbstore.Store, dirs appdirs.Dirs, interval time.Duration, gapMs int64, probeInterval time.Duration) *Manager {
	return &Manager{
		store:                store,
		dirs:                 dirs,
		interval:             interval,
		gapMs:                gapMs,
		probeInterval:        probeInterval,
		addressCheckInterval: DefaultAddressCheckInterval,
		cancels:              make(map[string]context.CancelFunc),
	}
}

// DefaultAddressCheckInterval is how often a phone on a dearer address than
// it has is checked at its cheaper ones (on top of right after the controller
// starts, and whenever it stops answering).
const DefaultAddressCheckInterval = time.Hour

// SetAddressCheckInterval changes how often phones are checked at cheaper
// addresses (see addressCheckInterval). Call before Start.
func (m *Manager) SetAddressCheckInterval(d time.Duration) { m.addressCheckInterval = d }

// Start launches the supervisor: an immediate reconciliation of DB phones
// against running goroutines, repeated every few seconds so a newly paired
// phone gets picked up without a restart.
func (m *Manager) Start() {
	m.rootCtx, m.rootStop = context.WithCancel(context.Background())
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.reconcile()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-m.rootCtx.Done():
				return
			case <-ticker.C:
				m.reconcile()
			}
		}
	}()
}

// Stop cancels every running per-phone loop and waits for them to exit.
func (m *Manager) Stop() {
	if m.rootStop != nil {
		m.rootStop()
	}
	m.wg.Wait()
}

// reconcile ensures exactly one goroutine is running per phone currently in
// the DB (handles newly-paired phones; an unpaired phone's goroutine is left
// to notice its phone record is gone on its next tick and exit — see
// syncOnePhone).
func (m *Manager) reconcile() {
	phones, err := m.store.ListPhones()
	if err != nil {
		log.Printf("syncer: list phones: %v", err)
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	seen := make(map[string]bool, len(phones))
	for _, p := range phones {
		seen[p.ID] = true
		if _, ok := m.cancels[p.ID]; ok {
			continue // already running
		}
		ctx, cancel := context.WithCancel(m.rootCtx)
		m.cancels[p.ID] = cancel
		m.wg.Add(1)
		go func(phoneID string) {
			defer m.wg.Done()
			m.syncLoop(ctx, phoneID)
		}(p.ID)
	}
	// Stop loops for phones no longer paired (unpair happened).
	for id, cancel := range m.cancels {
		if !seen[id] {
			cancel()
			delete(m.cancels, id)
		}
	}
}

// syncLoop is the per-phone poll loop. Runs one sync pass immediately, then
// on m.interval, until ctx is cancelled (root Stop(), or this phone was
// unpaired and reconcile() cancelled just this one). Every m.probeInterval,
// a tick whose sync pass reached the phone also probes its purged clips for
// eviction - riding the sync tick means an unreachable phone is never probed.
//
// A tick that reached the phone also checks, on the first tick and then every
// m.addressCheckInterval, whether a cheaper address of the phone's answers
// too, and moves it there (phoneaddr.Improve). Losing the phone is handled in
// runOnce, which fails over to the cheapest address that answers.
func (m *Manager) syncLoop(ctx context.Context, phoneID string) {
	var lastProbe, lastAddressCheck time.Time
	tick := func() {
		client, reached := m.runOnce(ctx, phoneID)
		if reached && time.Since(lastProbe) >= m.probeInterval {
			lastProbe = time.Now()
			m.probeEvictions(ctx, client, phoneID)
		}
		if reached && time.Since(lastAddressCheck) >= m.addressCheckInterval {
			lastAddressCheck = time.Now()
			if phone, err := m.store.GetPhone(phoneID); err == nil {
				phoneaddr.Improve(ctx, m.store, phone)
			}
		}
	}
	tick()
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick()
		}
	}
}

// runOnce performs one delta-pull-and-download pass for one phone. Never
// panics or blocks other phones on failure — errors are logged and the loop
// just tries again next tick. reached reports whether the phone answered
// its segment listing, with client the one that reached it.
func (m *Manager) runOnce(ctx context.Context, phoneID string) (client *phoneapi.Client, reached bool) {
	phone, err := m.store.GetPhone(phoneID)
	if err != nil {
		if errors.Is(err, dbstore.ErrNotFound) {
			return nil, false // unpaired since this tick was scheduled; reconcile will stop us
		}
		log.Printf("syncer[%s]: load phone: %v", phoneID, err)
		return nil, false
	}

	client = phoneapi.New(phone.BaseURL, phone.Token)
	resp, err := client.Segments(ctx, phone.SyncCursorMs)
	if errors.Is(err, phoneapi.ErrUnreachable) {
		// Its address may have changed: if another of its known addresses
		// reaches it, the cheapest that does becomes the address in use, for
		// every other caller too, and this tick goes on there.
		if moved, ok := phoneaddr.Failover(ctx, m.store, phone); ok {
			phone = moved
			client = phoneapi.New(phone.BaseURL, phone.Token)
			resp, err = client.Segments(ctx, phone.SyncCursorMs)
		}
	}
	if err != nil {
		// Unreachable/auth-failed/etc: this is exactly the "phone can be
		// flaky, don't let it wedge anything else" case — just log and let
		// the next tick retry. Fleet/Phone-detail surfaces reachability
		// live via its own GET /api/status call, not via this loop's state.
		log.Printf("syncer[%s]: poll segments: %v", phoneID, err)
		return client, false
	}
	if err := m.store.UpdatePhoneLastSeen(phoneID, dbstore.NowMs()); err != nil {
		log.Printf("syncer[%s]: update last_seen: %v", phoneID, err)
	}

	segments := resp.Segments
	sort.Slice(segments, func(i, j int) bool { return segments[i].CreatedAtMs < segments[j].CreatedAtMs })

	archiveDir, err := m.dirs.PhoneArchiveDir(phoneID)
	if err != nil {
		log.Printf("syncer[%s]: archive dir: %v", phoneID, err)
		return client, true
	}

	cursor := phone.SyncCursorMs
	for _, seg := range segments {
		exists, err := m.store.SegmentExists(phoneID, seg.Filename)
		if err != nil {
			log.Printf("syncer[%s]: check existing segment %s: %v", phoneID, seg.Filename, err)
			break // stop this tick; retry from here next time
		}
		if exists {
			// Already indexed (possibly since trashed/purged by the user) —
			// never re-download. Safe to advance past it.
			cursor = maxInt64(cursor, seg.CreatedAtMs)
			continue
		}

		localPath := filepath.Join(archiveDir, seg.Filename)
		thumbPath := filepath.Join(archiveDir, seg.Filename+".jpg")

		if err := downloadToFile(ctx, client.DownloadSegmentFile, seg.Filename, localPath); err != nil {
			if errors.Is(err, phoneapi.ErrEvicted) {
				// Phone already evicted this segment from its ring buffer
				// between listing it and us fetching it — a normal race,
				// not an error (see docs/design/http-api.md and the old
				// prototype's identical lesson). Never retry it: advance
				// past it and move on.
				log.Printf("syncer[%s]: segment %s already evicted, skipping", phoneID, seg.Filename)
				cursor = maxInt64(cursor, seg.CreatedAtMs)
				continue
			}
			// Any other failure (network hiccup, disk full, ...): stop this
			// tick here so the next tick retries this same segment, rather
			// than advancing the cursor past a segment we never actually got.
			log.Printf("syncer[%s]: download segment %s: %v", phoneID, seg.Filename, err)
			break
		}

		// Thumbnail is best-effort: a missing thumbnail shouldn't block
		// archiving the segment itself.
		if err := downloadToFile(ctx, client.DownloadSegmentThumbnail, seg.Filename, thumbPath); err != nil {
			log.Printf("syncer[%s]: download thumbnail %s: %v", phoneID, seg.Filename, err)
			thumbPath = ""
		}

		// The area of interest is best-effort too: without it the segment
		// just plays unadjusted.
		if err := saveAOI(ctx, client, seg.Filename, localPath+AOISuffix); err != nil {
			log.Printf("syncer[%s]: area of interest %s: %v", phoneID, seg.Filename, err)
		}

		endMs := seg.EndMs
		if endMs == 0 {
			endMs = seg.CreatedAtMs + seg.DurationMs
		}

		// Assign to a clip: extend the phone's open (active, most-recently-
		// ended) clip if this segment starts within gapMs of its end,
		// otherwise open a new one.
		clipID, err := m.assignClip(phoneID, seg, endMs)
		if err != nil {
			log.Printf("syncer[%s]: assign clip for %s: %v", phoneID, seg.Filename, err)
			break
		}

		// Stored relative to the archive dir (see appdirs.ArchiveRelPath).
		thumbRel := ""
		if thumbPath != "" {
			thumbRel = appdirs.ArchiveRelPath(phoneID, seg.Filename+".jpg")
		}
		err = m.store.UpsertSegment(dbstore.Segment{
			PhoneID:       phoneID,
			Filename:      seg.Filename,
			ClipID:        clipID,
			LocalPath:     appdirs.ArchiveRelPath(phoneID, seg.Filename),
			ThumbnailPath: thumbRel,
			CreatedAtMs:   seg.CreatedAtMs,
			DurationMs:    seg.DurationMs,
			EndMs:         endMs,
			SizeBytes:     seg.SizeBytes,
			Width:         seg.Width,
			Height:        seg.Height,
		})
		if err != nil {
			log.Printf("syncer[%s]: index segment %s: %v", phoneID, seg.Filename, err)
			break
		}

		// Only now — file downloaded, clip assigned, segment row inserted —
		// is it safe to move the cursor. A crash right here re-pulls this
		// same segment next run; UpsertSegment's ON CONFLICT DO NOTHING makes
		// that idempotent (the clip may end up over-counted by one on that
		// rare path — acceptable; the counts are display sugar).
		cursor = maxInt64(cursor, seg.CreatedAtMs)
		if err := m.store.AdvanceSyncCursor(phoneID, cursor); err != nil {
			log.Printf("syncer[%s]: advance cursor: %v", phoneID, err)
		}
	}
	return client, true
}

// assignClip returns the clip id a freshly-downloaded segment belongs to,
// extending the phone's current open clip when the segment is contiguous with
// it (gap <= m.gapMs) or creating a new active clip otherwise.
func (m *Manager) assignClip(phoneID string, seg phoneapi.SegmentMeta, endMs int64) (string, error) {
	open, err := m.store.GetOpenClip(phoneID)
	if err == nil && seg.CreatedAtMs-open.EndedAtMs <= m.gapMs {
		if err := m.store.ExtendClip(open.ID, endMs, seg.SizeBytes); err != nil {
			return "", err
		}
		return open.ID, nil
	}
	if err != nil && !errors.Is(err, dbstore.ErrNotFound) {
		return "", err
	}
	clip := dbstore.Clip{
		ID:           dbstore.NewClipID(),
		PhoneID:      phoneID,
		StartedAtMs:  seg.CreatedAtMs,
		EndedAtMs:    endMs,
		SegmentCount: 1,
		SizeBytes:    seg.SizeBytes,
		State:        dbstore.ClipActive,
		CreatedAtMs:  dbstore.NowMs(),
	}
	if err := m.store.InsertClip(clip); err != nil {
		return "", err
	}
	return clip.ID, nil
}

// saveAOI writes the segment's area of interest to destPath, or nothing when
// it had none. A phone without the route answers 404 (ErrEvicted), which is
// also "nothing to write" rather than a failure.
func saveAOI(ctx context.Context, client *phoneapi.Client, filename, destPath string) error {
	aoi, err := client.SegmentAOI(ctx, filename)
	if errors.Is(err, phoneapi.ErrEvicted) || (err == nil && aoi == nil) {
		return nil
	}
	if err != nil {
		return err
	}
	data, err := json.Marshal(aoi)
	if err != nil {
		return err
	}
	tmpPath := destPath + ".part"
	if err := os.WriteFile(tmpPath, data, 0o644); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, destPath)
}

// downloadToFile streams a phoneapi binary download to disk. Written to a
// ".part" temp file and renamed into place on success, so a crash mid-write
// never leaves a truncated file at the final path for the gallery to trip
// over.
func downloadToFile(ctx context.Context, fetch func(context.Context, string) (io.ReadCloser, error), filename, destPath string) error {
	rc, err := fetch(ctx, filename)
	if err != nil {
		return err
	}
	defer rc.Close()

	tmpPath := destPath + ".part"
	f, err := os.Create(tmpPath)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, rc); err != nil {
		f.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, destPath)
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
