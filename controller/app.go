package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"panopticon-controller/internal/appdirs"
	"panopticon-controller/internal/calibration"
	"panopticon-controller/internal/dbstore"
	"panopticon-controller/internal/pairing"
	"panopticon-controller/internal/phoneaddr"
	"panopticon-controller/internal/phoneapi"
	"panopticon-controller/internal/syncer"
	"panopticon-controller/internal/unpair"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// App is the Wails-bound backend: every exported method here becomes
// callable from the frontend as window.go.main.App.<Method>(...).
type App struct {
	ctx      context.Context
	store    *dbstore.Store
	dirs     appdirs.Dirs
	syncMgr  *syncer.Manager
	quitting bool
	quitOnce sync.Once

	// livePriorMode remembers the mode a phone was in before StartLivePreview
	// switched it to "live", so StopLivePreview can put it back. Keyed by
	// phoneID; guarded by liveMu.
	liveMu        sync.Mutex
	livePriorMode map[string]string

	// calibCamerasSeen is, per calibration runID, the camerasCompleted count the last
	// GetCalibrationProgress poll stored at - so a sweep's cameras are pulled in as each one
	// finishes, without re-fetching the result on every poll. Guarded by calibMu.
	calibMu          sync.Mutex
	calibCamerasSeen map[string]int
}

func NewApp(store *dbstore.Store, dirs appdirs.Dirs, syncMgr *syncer.Manager) *App {
	return &App{store: store, dirs: dirs, syncMgr: syncMgr, livePriorMode: map[string]string{}, calibCamerasSeen: map[string]int{}}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
}

// ---- View types returned to the frontend ----

type PhoneView struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Manufacturer   string `json:"manufacturer"`
	Model          string `json:"model"`
	BaseURL        string `json:"baseUrl"`
	Reachable      bool   `json:"reachable"`
	Status         string `json:"status"` // "recording" | "standby" | "overheated" | "unreachable"
	BatteryPercent int    `json:"batteryPercent"`
	HasBattery     bool   `json:"hasBattery"`
	Charging       bool   `json:"charging"`
	// Plugged and the battery current are independent: a phone can be on power
	// and still draining, which Charging (the charge status) can't tell apart
	// from unplugged. HasBatteryCurrent is false when the phone can't report
	// the current.
	Plugged           bool   `json:"plugged"`
	PowerSource       string `json:"powerSource"`
	HasBatteryCurrent bool   `json:"hasBatteryCurrent"`
	BatteryCurrentMa  int    `json:"batteryCurrentMa"`
	// HasThermal is false both when the phone is unreachable and when it runs an Android old
	// enough to have no thermal API (the BLU G5, API 28). Either way the UI draws no icon —
	// a phone that cannot report its thermal state is not the same as one reporting "cool".
	HasThermal      bool   `json:"hasThermal"`
	ThermalLevel    string `json:"thermalLevel"`
	ThermalSeverity int    `json:"thermalSeverity"`
	LastSeenMs      int64  `json:"lastSeenMs"`
	SyncCursorMs    int64  `json:"syncCursorMs"`
	DiskUsageBytes  int64  `json:"diskUsageBytes"`
}

// ListPhones returns every paired phone from the local DB only — no network
// round trip. Name, id and disk usage are all known locally, and neither the
// Fleet screen's row list nor the Gallery's phone-filter chips render the
// live-status fields (Reachable/Status/BatteryPercent/Charging) this method
// used to fetch by probing every phone's /status endpoint concurrently and
// blocking on the slowest (or least reachable) one for up to its full
// metadata timeout. That per-phone network probe is exactly what
// GetPhoneDetail already does for the one phone actually being viewed, so
// dropping it here costs nothing and removes the multi-second stall those
// screens previously showed just to render names the DB already had.
func (a *App) ListPhones() ([]PhoneView, error) {
	phones, err := a.store.ListPhones()
	if err != nil {
		return nil, err
	}

	views := make([]PhoneView, len(phones))
	for i, p := range phones {
		views[i] = PhoneView{
			ID: p.ID, Name: p.Name, Manufacturer: p.Manufacturer, Model: p.Model,
			BaseURL: p.BaseURL, LastSeenMs: p.LastSeenMs, SyncCursorMs: p.SyncCursorMs,
		}
		usage, _ := a.store.DiskUsageBytes(p.ID)
		views[i].DiskUsageBytes = usage
	}
	return views, nil
}

func (a *App) ctxOrBackground() context.Context {
	if a.ctx != nil {
		return a.ctx
	}
	return context.Background()
}

// ---- Add phone ----

type ParsedInvite struct {
	Address string `json:"address"`
	Code    string `json:"code"`
	OK      bool   `json:"ok"`
}

// ParseInviteURL lets the frontend auto-fill both paste-form fields when
// either receives a full invite URL, per docs/design/decisions/0003-pairing-and-unpairing.md's
// Add-phone flow.
func (a *App) ParseInviteURL(raw string) ParsedInvite {
	addr, code, ok := phoneapi.ParseInviteURL(raw)
	return ParsedInvite{Address: addr, Code: code, OK: ok}
}

type AddPhoneResult struct {
	OK      bool       `json:"ok"`
	Outcome string     `json:"outcome"` // "ok" | "unreachable" | "invalid_invite" | "other"
	Message string     `json:"message"`
	Phone   *PhoneView `json:"phone,omitempty"`
}

// AddPhone drives POST /api/pair via internal/pairing and reports a
// classified outcome so the UI can show the two distinct failure messages
// docs/design/decisions/0003-pairing-and-unpairing.md calls for (unreachable address vs. invalid invite).
func (a *App) AddPhone(address, code string) AddPhoneResult {
	ctx, cancel := context.WithTimeout(a.ctxOrBackground(), 20*time.Second)
	defer cancel()

	result, err := pairing.AddPhone(ctx, a.store, address, code)
	if err != nil {
		var pe *pairing.Error
		if errors.As(err, &pe) {
			outcome := "other"
			switch pe.Outcome {
			case pairing.OutcomeUnreachable:
				outcome = "unreachable"
			case pairing.OutcomeInvalidInvite:
				outcome = "invalid_invite"
			}
			return AddPhoneResult{OK: false, Outcome: outcome, Message: pe.Message}
		}
		return AddPhoneResult{OK: false, Outcome: "other", Message: err.Error()}
	}

	return AddPhoneResult{
		OK:      true,
		Outcome: "ok",
		Phone: &PhoneView{
			ID: result.PhoneID, Name: result.Name,
			Manufacturer: result.Manufacturer, Model: result.Model,
			Status: "standby",
		},
	}
}

// ---- Phone detail ----

type PhoneDetailView struct {
	Phone       PhoneView        `json:"phone"`
	Status      *phoneapi.Status `json:"status,omitempty"`
	StatusError string           `json:"statusError,omitempty"`
	Config      *phoneapi.Config `json:"config,omitempty"`
	ConfigError string           `json:"configError,omitempty"`
	Calibration calibration.View `json:"calibration"`
}

// GetPhoneDetail is the Phone-detail screen's data source: raw
// GET /api/status + GET /api/config (live preview / adjusters are still out
// of scope for this slice), plus the manufacturer+model calibration lookup
// (docs/design/decisions/0009-calibration-model.md) — re-checked
// opportunistically against the phone on every open.
func (a *App) GetPhoneDetail(phoneID string) (PhoneDetailView, error) {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return PhoneDetailView{}, err
	}
	usage, _ := a.store.DiskUsageBytes(phoneID)

	view := PhoneView{
		ID: phone.ID, Name: phone.Name, Manufacturer: phone.Manufacturer, Model: phone.Model,
		BaseURL: phone.BaseURL, LastSeenMs: phone.LastSeenMs, SyncCursorMs: phone.SyncCursorMs,
		DiskUsageBytes: usage,
	}

	client := phoneapi.New(phone.BaseURL, phone.Token)
	detail := PhoneDetailView{Phone: view}

	status, err := client.Status(a.ctxOrBackground())
	if errors.Is(err, phoneapi.ErrUnreachable) {
		// Try its other known addresses now rather than leaving that to the
		// next sync tick, so opening an unreachable phone reconnects it.
		if moved, ok := phoneaddr.Failover(a.ctxOrBackground(), a.store, phone); ok {
			phone = moved
			detail.Phone.BaseURL = phone.BaseURL
			client = phoneapi.New(phone.BaseURL, phone.Token)
			status, err = client.Status(a.ctxOrBackground())
		}
	}
	if err != nil {
		detail.StatusError = err.Error()
		detail.Phone.Reachable = false
		detail.Phone.Status = "unreachable"
	} else {
		detail.Status = &status
		detail.Phone.Reachable = true
		detail.Phone.HasBattery = true
		detail.Phone.BatteryPercent = status.BatteryPercent
		detail.Phone.Charging = status.Charging
		detail.Phone.Plugged = status.Plugged
		detail.Phone.PowerSource = status.PowerSource
		if status.BatteryCurrentMa != nil {
			detail.Phone.HasBatteryCurrent = true
			detail.Phone.BatteryCurrentMa = *status.BatteryCurrentMa
		}
		detail.Phone.HasThermal = status.Thermal.Supported
		detail.Phone.ThermalLevel = status.Thermal.Level
		detail.Phone.ThermalSeverity = status.Thermal.Severity
		switch status.Status {
		case "recording", "overheated":
			detail.Phone.Status = status.Status
		default:
			detail.Phone.Status = "standby"
		}
	}

	config, err := client.Config(a.ctxOrBackground())
	if err != nil {
		detail.ConfigError = err.Error()
	} else {
		detail.Config = &config
	}

	// Re-check calibration against the phone opportunistically (cheap: one
	// GET that 404s fast if the phone has nothing). Never fatal — a failure
	// just means we show whatever's already cached for this model.
	if detail.Phone.Reachable {
		if _, err := calibration.IngestOpportunistic(a.ctxOrBackground(), a.store, phone); err != nil {
			log.Printf("phone detail: calibration re-check for %s: %v", phoneID, err)
		}
	}
	calView, err := calibration.Lookup(a.store, phone)
	if err != nil {
		log.Printf("phone detail: calibration lookup for %s: %v", phoneID, err)
	}
	detail.Calibration = calView

	return detail, nil
}

// ---- Addresses (editable from Phone detail) ----

type PhoneAddressView struct {
	Address string `json:"address"`
	// Active marks the address in use: the one the phone last answered at.
	Active bool `json:"active"`
	// Reach is what checking this address found when the list was saved
	// ("ok" | "unreachable" | "wrong_phone" | "error"); empty when the list
	// was only read.
	Reach string `json:"reach,omitempty"`
	// Kind is the network it reaches the phone over, cheapest first: "lan"
	// (this computer's own network), "private" (another private network),
	// "tailscale", "internet", or "unknown" (it doesn't resolve). Of the
	// addresses that answer, the cheapest is used.
	Kind string `json:"kind"`
}

type PhoneAddressesResult struct {
	OK        bool               `json:"ok"`
	Error     string             `json:"error,omitempty"`
	Addresses []PhoneAddressView `json:"addresses"`
}

// GetPhoneAddresses lists every address a phone is known to answer at, from
// the local DB only.
func (a *App) GetPhoneAddresses(phoneID string) PhoneAddressesResult {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return PhoneAddressesResult{Error: err.Error()}
	}
	addresses, err := a.store.PhoneAddresses(phoneID)
	if err != nil {
		return PhoneAddressesResult{Error: err.Error()}
	}
	kinds := phoneaddr.Kinds(a.ctxOrBackground(), addresses)
	return PhoneAddressesResult{OK: true, Addresses: addressViews(addresses, phone.BaseURL, nil, kinds)}
}

// SetPhoneAddresses replaces a paired phone's addresses, so a phone whose IP
// changed (or that has more than one) needs no re-pair. Each address is
// checked with the phone's token first. One that answers as a different phone
// fails the whole save; one that doesn't answer is kept, since it may be an
// address the phone only has some of the time. The address in use becomes the
// cheapest that reached the phone (see phoneaddr.Kind; the list's order breaks
// ties), else the current one if still listed, else the first listed.
func (a *App) SetPhoneAddresses(phoneID string, entered []string) PhoneAddressesResult {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return PhoneAddressesResult{Error: err.Error()}
	}
	var addresses []string
	for _, e := range entered {
		if b := phoneapi.NormalizeAddress(e); b != "" && !slices.Contains(addresses, b) {
			addresses = append(addresses, b)
		}
	}
	if len(addresses) == 0 {
		return PhoneAddressesResult{Error: "Enter at least one address."}
	}

	ctx, cancel := context.WithTimeout(a.ctxOrBackground(), 10*time.Second)
	defer cancel()
	reach := phoneaddr.CheckAll(ctx, addresses, phone.Token)
	kinds := phoneaddr.Kinds(ctx, addresses)
	for i, r := range reach {
		if r == phoneaddr.ReachWrongPhone {
			return PhoneAddressesResult{
				Error:     fmt.Sprintf("%s answered, but not as %s: it's another phone, or this phone no longer accepts this controller.", addresses[i], phone.Name),
				Addresses: addressViews(addresses, "", reach, kinds),
			}
		}
	}

	active := addresses[0]
	if i := phoneaddr.Cheapest(kinds, reach); i >= 0 {
		active = addresses[i]
	} else if slices.Contains(addresses, phone.BaseURL) {
		active = phone.BaseURL
	}
	if err := a.store.SetPhoneAddresses(phoneID, addresses, active); err != nil {
		return PhoneAddressesResult{Error: err.Error()}
	}
	return PhoneAddressesResult{OK: true, Addresses: addressViews(addresses, active, reach, kinds)}
}

func addressViews(addresses []string, active string, reach []phoneaddr.Reach, kinds []phoneaddr.Kind) []PhoneAddressView {
	out := make([]PhoneAddressView, len(addresses))
	for i, addr := range addresses {
		out[i] = PhoneAddressView{Address: addr, Active: addr == active, Kind: string(kinds[i])}
		if reach != nil {
			out[i].Reach = string(reach[i])
		}
	}
	return out
}

// ---- Config (editable from Phone detail) ----

type ConfigResult struct {
	OK     bool             `json:"ok"`
	Error  string           `json:"error,omitempty"`
	Config *phoneapi.Config `json:"config,omitempty"`
}

// SetConfig batch-updates a phone's device config (POST /api/config) and returns
// the full resulting document so the form can re-seed from it. (Frame rotation
// is a camera setting - see SetCameraControls.)
func (a *App) SetConfig(phoneID string, patch phoneapi.ConfigPatch) ConfigResult {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return ConfigResult{Error: err.Error()}
	}
	client := phoneapi.New(phone.BaseURL, phone.Token)
	cfg, err := client.SetConfig(a.ctxOrBackground(), patch)
	if err != nil {
		return ConfigResult{Error: err.Error()}
	}
	// The device name is the phone's name — keep the local pairing row in sync
	// so it propagates through Fleet, Gallery filters and clip attribution.
	if cfg.DeviceName != "" && cfg.DeviceName != phone.Name {
		if err := a.store.UpdatePhoneName(phoneID, cfg.DeviceName); err != nil {
			log.Printf("set config: rename phone %s: %v", phoneID, err)
		}
	}
	return ConfigResult{OK: true, Config: &cfg}
}

// ---- Recording (start/stop from Phone detail's command bar) ----

// SetRecording moves a phone into ("record") or out of ("standby") its
// motion-gated recording pipeline. This is the one controller-initiated path
// that *starts* recording; every camera-exclusive feature (live preview,
// calibration) still requires the phone be taken to standby first.
func (a *App) SetRecording(phoneID string, recording bool) CameraActionResult {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return CameraActionResult{Outcome: "other", Message: err.Error()}
	}
	client := phoneapi.New(phone.BaseURL, phone.Token)
	mode := "standby"
	if recording {
		mode = "record"
	}
	err = client.SetMode(a.ctxOrBackground(), mode)
	switch {
	case err == nil:
		return CameraActionResult{OK: true, Outcome: "ok"}
	case errors.Is(err, phoneapi.ErrUnreachable):
		return CameraActionResult{Outcome: "unreachable", Message: "Could not reach the phone."}
	default:
		return CameraActionResult{Outcome: "other", Message: err.Error()}
	}
}

// StopRecordingToLive stops a phone's recording while someone is watching it:
// the phone goes to "live" rather than "standby", which on a phone with one
// pipeline for both is a flag - the camera, and the viewer's stream, carry on.
// Turning the preview off afterwards (StopLivePreview) returns it to standby,
// as if live had been entered from there. A phone build that still answers
// record -> live with a 409 goes to standby instead, as SetRecording would.
func (a *App) StopRecordingToLive(phoneID string) CameraActionResult {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return CameraActionResult{Outcome: "other", Message: err.Error()}
	}
	client := phoneapi.New(phone.BaseURL, phone.Token)
	err = client.SetMode(a.ctxOrBackground(), "live")
	var httpErr *phoneapi.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusConflict {
		return a.SetRecording(phoneID, false)
	}
	switch {
	case err == nil:
		a.liveMu.Lock()
		a.livePriorMode[phoneID] = "standby"
		a.liveMu.Unlock()
		return CameraActionResult{OK: true, Outcome: "ok"}
	case errors.Is(err, phoneapi.ErrUnreachable):
		return CameraActionResult{Outcome: "unreachable", Message: "Could not reach the phone."}
	default:
		return CameraActionResult{Outcome: "other", Message: err.Error()}
	}
}

// ---- Calibration (re-run driven from Phone detail) ----

type CalibrationStartResult struct {
	OK      bool   `json:"ok"`
	Outcome string `json:"outcome"` // "ok" | "running" | "recording" | "overheated" | "unreachable" | "other"
	RunID   string `json:"runId,omitempty"`
	Message string `json:"message,omitempty"`
}

// StartCalibration triggers a device-wide sweep on one phone (Phone detail's
// "Run calibration" / "Re-run" action). Poll GetCalibrationProgress with the
// returned runId; the completed result is ingested into the model-keyed
// store automatically once the sweep finishes.
func (a *App) StartCalibration(phoneID string) CalibrationStartResult {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return CalibrationStartResult{Outcome: "other", Message: err.Error()}
	}
	client := phoneapi.New(phone.BaseURL, phone.Token)
	resp, err := client.StartCalibration(a.ctxOrBackground())
	switch {
	case err == nil:
		return CalibrationStartResult{OK: true, Outcome: "ok", RunID: resp.RunID}
	case errors.Is(err, phoneapi.ErrCalibrationRunning):
		return CalibrationStartResult{Outcome: "running", Message: "A calibration sweep is already running on this phone."}
	case errors.Is(err, phoneapi.ErrPhoneRecording):
		return CalibrationStartResult{Outcome: "recording", Message: "The phone is recording. Stop recording on the phone before calibrating."}
	case errors.Is(err, phoneapi.ErrPhoneOverheated):
		return CalibrationStartResult{Outcome: "overheated", Message: overheatedMessage}
	case errors.Is(err, phoneapi.ErrUnreachable):
		return CalibrationStartResult{Outcome: "unreachable", Message: "Could not reach the phone."}
	default:
		return CalibrationStartResult{Outcome: "other", Message: err.Error()}
	}
}

// overheatedMessage is what the camera actions say while the phone's thermal guard has
// its camera shut down (docs/design/decisions/0014-thermal-safety-shutdown.md).
const overheatedMessage = "The phone is too hot and has shut its camera down. It resumes on its own once it cools."

// ---- Live preview (driven from Phone detail) ----

type LivePreviewResult struct {
	OK           bool   `json:"ok"`
	Outcome      string `json:"outcome"` // "ok" | "recording" | "overheated" | "unreachable" | "other"
	PlaylistPath string `json:"playlistPath,omitempty"`
	Message      string `json:"message,omitempty"`
}

// StartLivePreview starts one phone's HLS broadcast, returning the same-origin
// playlist path the frontend should hand to hls.js (served by liveProxyHandler).
//
// A recording phone is not moved out of record: it broadcasts off its recording
// encoder, and the recording carries on. If it won't - a phone build that
// predates that, or one too warm to spare it - the answer is Outcome
// "recording", and the caller falls back to stills. Otherwise the phone is
// moved into live mode first.
//
// maxSize is the player's display box, "<w>x<h>" in physical pixels ("" for
// none), passed to the phone so its live encoder opens at the size this viewer
// needs (docs/design/decisions/0018-live-view-own-encoder.md). A malformed one
// is dropped.
func (a *App) StartLivePreview(phoneID string, maxSize string) LivePreviewResult {
	if !viewerMaxSizePattern.MatchString(maxSize) {
		maxSize = ""
	}
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return LivePreviewResult{Outcome: "other", Message: err.Error()}
	}
	client := phoneapi.New(phone.BaseURL, phone.Token)

	status, err := client.Status(a.ctxOrBackground())
	if err != nil {
		if errors.Is(err, phoneapi.ErrUnreachable) {
			return LivePreviewResult{Outcome: "unreachable", Message: "Could not reach the phone."}
		}
		return LivePreviewResult{Outcome: "other", Message: err.Error()}
	}
	if status.Status == "overheated" {
		return LivePreviewResult{Outcome: "overheated", Message: overheatedMessage}
	}
	if status.Mode == "record" {
		return a.startLiveWhileRecording(phoneID, client, maxSize)
	}

	priorMode := status.Mode // "standby" or already "live"
	if status.Mode != "live" {
		if err := client.SetMode(a.ctxOrBackground(), "live"); err != nil {
			if errors.Is(err, phoneapi.ErrUnreachable) {
				return LivePreviewResult{Outcome: "unreachable", Message: "Could not reach the phone."}
			}
			return LivePreviewResult{Outcome: "other", Message: err.Error()}
		}
	}
	// A cold front-facing camera can take several seconds to arm; the phone
	// answers 503 + retryAfterMs while it does. Keep retrying for ~20s before
	// giving up so the caller doesn't see a spurious "live camera unavailable".
	if _, err := client.LiveStartAwaitReady(a.ctxOrBackground(), 20*time.Second, maxSize); err != nil {
		if errors.Is(err, phoneapi.ErrUnreachable) {
			return LivePreviewResult{Outcome: "unreachable", Message: "Could not reach the phone."}
		}
		return LivePreviewResult{Outcome: "other", Message: err.Error()}
	}

	a.liveMu.Lock()
	a.livePriorMode[phoneID] = priorMode
	a.liveMu.Unlock()

	return LivePreviewResult{OK: true, Outcome: "ok", PlaylistPath: "/live/" + phoneID + "/live.m3u8"}
}

// startLiveWhileRecording is StartLivePreview for a phone in record mode: ask
// it to broadcast off its recording encoder, with no mode change. A 409 is the
// phone declining - an older build, or warm - and comes back as "recording".
func (a *App) startLiveWhileRecording(phoneID string, client *phoneapi.Client, maxSize string) LivePreviewResult {
	// No mode to restore when this stops: StopLivePreview only stops the stream.
	a.liveMu.Lock()
	delete(a.livePriorMode, phoneID)
	a.liveMu.Unlock()

	if _, err := client.LiveStartAwaitReady(a.ctxOrBackground(), 20*time.Second, maxSize); err != nil {
		var httpErr *phoneapi.HTTPError
		switch {
		case errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusConflict:
			return LivePreviewResult{Outcome: "recording", Message: phoneErrorText(httpErr.Body, "The phone is recording and is not serving live video.")}
		case errors.Is(err, phoneapi.ErrUnreachable):
			return LivePreviewResult{Outcome: "unreachable", Message: "Could not reach the phone."}
		default:
			return LivePreviewResult{Outcome: "other", Message: err.Error()}
		}
	}
	return LivePreviewResult{OK: true, Outcome: "ok", PlaylistPath: "/live/" + phoneID + "/live.m3u8"}
}

// phoneErrorText is the "error" field of a phone's JSON error body, or fallback.
func phoneErrorText(body, fallback string) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(body), &e) == nil && e.Error != "" {
		return e.Error
	}
	return fallback
}

// StopLivePreview ends the broadcast. A phone that is recording only stops
// streaming: its mode is never touched, whoever started the recording. Otherwise
// the phone goes back to the mode it was in before StartLivePreview (defaulting
// to "record", the sticky resting mode). Best-effort: a phone that's already
// unreachable just stops on its own via its inactivity watchdog.
func (a *App) StopLivePreview(phoneID string) error {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return err
	}
	client := phoneapi.New(phone.BaseURL, phone.Token)

	a.liveMu.Lock()
	prior, ok := a.livePriorMode[phoneID]
	delete(a.livePriorMode, phoneID)
	a.liveMu.Unlock()

	_ = client.LiveStop(a.ctxOrBackground())
	if status, err := client.Status(a.ctxOrBackground()); err == nil && status.Mode != "live" {
		// Recording (or already in standby): there is no live mode to leave.
		return nil
	}
	if !ok || prior == "" || prior == "live" {
		prior = "record"
	}
	return client.SetMode(a.ctxOrBackground(), prior)
}

type CalibrationProgressResult struct {
	OK       bool                          `json:"ok"`
	Error    string                        `json:"error,omitempty"`
	Progress *phoneapi.CalibrationProgress `json:"progress,omitempty"`
	// Stored is set true on a poll where cameras the sweep finished were
	// ingested into the model-keyed calibration store.
	Stored bool `json:"stored"`
}

// GetCalibrationProgress polls one phone's sweep. Each time another camera
// finishes - and once more when the sweep stops, however it stops - this pulls
// the phone's completed result and stores its cameras under the phone's
// manufacturer+model key; the cameras this run finished overwrite
// unconditionally (a manual re-run always wins, per the data model).
func (a *App) GetCalibrationProgress(phoneID, runID string) CalibrationProgressResult {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return CalibrationProgressResult{Error: err.Error()}
	}
	client := phoneapi.New(phone.BaseURL, phone.Token)
	prog, err := client.CalibrationStatusCall(a.ctxOrBackground(), runID)
	if err != nil {
		return CalibrationProgressResult{Error: err.Error()}
	}

	res := CalibrationProgressResult{OK: true, Progress: &prog}
	if !a.calibrationCamerasToStore(prog) {
		return res
	}
	result, raw, rerr := client.CalibrationResultRaw(a.ctxOrBackground())
	if errors.Is(rerr, phoneapi.ErrNoCalibrationResult) {
		return res // stopped before finishing any camera
	}
	if rerr != nil {
		log.Printf("calibration progress: fetch completed result for %s: %v", phoneID, rerr)
		return res
	}
	n, err := calibration.StoreRun(a.store, phone, result, raw, prog.RunID)
	if err != nil {
		log.Printf("calibration progress: store result for %s: %v", phoneID, err)
	}
	res.Stored = n > 0
	return res
}

// calibrationCamerasToStore reports whether a poll should pull the phone's
// completed result: a camera finished since the last pull, or the sweep has
// stopped. Forgets the run once it has stopped.
func (a *App) calibrationCamerasToStore(prog phoneapi.CalibrationProgress) bool {
	a.calibMu.Lock()
	defer a.calibMu.Unlock()
	if prog.Status != "running" {
		delete(a.calibCamerasSeen, prog.RunID)
		return true
	}
	if prog.CamerasCompleted > a.calibCamerasSeen[prog.RunID] {
		a.calibCamerasSeen[prog.RunID] = prog.CamerasCompleted
		return true
	}
	return false
}

// CancelCalibration cooperatively stops an in-progress sweep on one phone.
func (a *App) CancelCalibration(phoneID, runID string) error {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return err
	}
	client := phoneapi.New(phone.BaseURL, phone.Token)
	return client.CancelCalibration(a.ctxOrBackground(), runID)
}

type EraseCalibrationResult struct {
	OK      bool   `json:"ok"`
	Outcome string `json:"outcome"` // "ok" | "running" | "unreachable" | "other"
	Message string `json:"message,omitempty"`
}

// EraseCalibration erases one phone's calibration: the phone drops its completed
// and in-progress calibration, then the controller drops every camera that phone
// supplied to its model's stored calibration. Cameras other phones of the same
// model supplied stay. The controller's copy is only touched once the phone has
// erased its own, so the two never disagree about what this phone calibrated.
func (a *App) EraseCalibration(phoneID string) EraseCalibrationResult {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return EraseCalibrationResult{Outcome: "other", Message: err.Error()}
	}
	client := phoneapi.New(phone.BaseURL, phone.Token)
	switch err := client.EraseCalibration(a.ctxOrBackground()); {
	case errors.Is(err, phoneapi.ErrCalibrationRunning):
		return EraseCalibrationResult{Outcome: "running", Message: "A calibration sweep is running on this phone. Cancel it before erasing."}
	case errors.Is(err, phoneapi.ErrUnreachable):
		return EraseCalibrationResult{Outcome: "unreachable", Message: "Could not reach the phone."}
	case err != nil:
		return EraseCalibrationResult{Outcome: "other", Message: err.Error()}
	}
	if err := a.store.DeleteCameraCalibrationsFromPhone(phoneID); err != nil {
		return EraseCalibrationResult{Outcome: "other", Message: err.Error()}
	}
	return EraseCalibrationResult{OK: true, Outcome: "ok"}
}

// ---- Camera selection + manual controls (driven from Phone detail) ----

type CamerasResult struct {
	OK      bool                  `json:"ok"`
	Error   string                `json:"error,omitempty"`
	Cameras []phoneapi.CameraInfo `json:"cameras"`
}

// ListCameras returns the phone's physical cameras and which one is active.
func (a *App) ListCameras(phoneID string) CamerasResult {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return CamerasResult{Error: err.Error()}
	}
	client := phoneapi.New(phone.BaseURL, phone.Token)
	resp, err := client.Cameras(a.ctxOrBackground())
	if err != nil {
		return CamerasResult{Error: err.Error()}
	}
	return CamerasResult{OK: true, Cameras: resp.Cameras}
}

type CameraActionResult struct {
	OK      bool   `json:"ok"`
	Outcome string `json:"outcome"` // "ok" | "unknown_camera" | "invalid_key" | "conflict" | "unreachable" | "other"
	Message string `json:"message,omitempty"`
	// InvalidKey is set only with outcome "invalid_key" or "conflict".
	InvalidKey string `json:"invalidKey,omitempty"`
	// State is the phone's resulting camera state, on a successful SetCameraControls. The phone
	// derives state the caller cannot predict - most of all the absolute zoom view a viewer-space
	// selection composes to, and the hardware/GL split it resolves into - so returning it here
	// saves the UI a follow-up read to find out what its own request actually did.
	State *phoneapi.CameraStateResponse `json:"state,omitempty"`
}

// SetActiveCamera switches which physical camera the phone's pipelines use.
// This is a disruptive reconfigure on the phone (like a mode switch); a camera
// switch mid-recording ends the current clip and starts a new one.
func (a *App) SetActiveCamera(phoneID, cameraID string) CameraActionResult {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return CameraActionResult{Outcome: "other", Message: err.Error()}
	}
	client := phoneapi.New(phone.BaseURL, phone.Token)
	_, err = client.SetActiveCamera(a.ctxOrBackground(), cameraID)
	switch {
	case err == nil:
		return CameraActionResult{OK: true, Outcome: "ok"}
	case errors.Is(err, phoneapi.ErrUnknownCamera):
		return CameraActionResult{Outcome: "unknown_camera", Message: "The phone has no camera with that id."}
	case errors.Is(err, phoneapi.ErrUnreachable):
		return CameraActionResult{Outcome: "unreachable", Message: "Could not reach the phone."}
	default:
		return CameraActionResult{Outcome: "other", Message: err.Error()}
	}
}

// CameraControlsView is Phone-detail's adjuster-panel data source: the active
// camera's declared ranges, the current manual-control state, and the model's
// calibration cameras (for the zoom-rect picker's predicted-crop overlay).
type CameraControlsView struct {
	OK           bool                          `json:"ok"`
	Error        string                        `json:"error,omitempty"`
	Capabilities *phoneapi.CameraCapabilities  `json:"capabilities,omitempty"`
	State        *phoneapi.CameraStateResponse `json:"state,omitempty"`
	Calibration  calibration.View              `json:"calibration"`
}

// GetCameraControls fetches GET /api/camera/capabilities (active camera) +
// GET /api/camera/state in one round trip for the adjuster panel, plus the
// model-keyed calibration summary already used elsewhere in Phone detail.
func (a *App) GetCameraControls(phoneID string) CameraControlsView {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return CameraControlsView{Error: err.Error()}
	}
	client := phoneapi.New(phone.BaseURL, phone.Token)

	state, err := client.CameraState(a.ctxOrBackground())
	if err != nil {
		return CameraControlsView{Error: err.Error()}
	}
	caps, err := client.CameraCapabilities(a.ctxOrBackground(), state.CameraID)
	if err != nil {
		return CameraControlsView{Error: err.Error()}
	}
	calView, cerr := calibration.Lookup(a.store, phone)
	if cerr != nil {
		log.Printf("camera controls: calibration lookup for %s: %v", phoneID, cerr)
	}
	return CameraControlsView{OK: true, Capabilities: &caps, State: &state, Calibration: calView}
}

// SetCameraControls applies a new manual-control state on the phone
// (validate-then-apply; a bad key comes back as outcome "invalid_key" naming
// the field). The phone persists the state so it also governs recording. A
// key the camera's mode doesn't take - a manual control in auto - comes back
// as outcome "conflict", also naming the field.
func (a *App) SetCameraControls(phoneID string, patch phoneapi.CameraStatePatch) CameraActionResult {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return CameraActionResult{Outcome: "other", Message: err.Error()}
	}
	client := phoneapi.New(phone.BaseURL, phone.Token)
	state, err := client.SetCameraState(a.ctxOrBackground(), patch)
	switch {
	case err == nil:
		return CameraActionResult{OK: true, Outcome: "ok", State: &state}
	case errors.Is(err, phoneapi.ErrUnreachable):
		return CameraActionResult{Outcome: "unreachable", Message: "Could not reach the phone."}
	default:
		var ck *phoneapi.InvalidControlKeyError
		if errors.As(err, &ck) {
			return CameraActionResult{Outcome: "invalid_key", InvalidKey: ck.Key, Message: ck.Reason}
		}
		var cc *phoneapi.ControlConflictError
		if errors.As(err, &cc) {
			return CameraActionResult{Outcome: "conflict", InvalidKey: cc.Key, Message: cc.Reason}
		}
		return CameraActionResult{Outcome: "other", Message: err.Error()}
	}
}

// ComputeEffectiveRect maps a requested zoom + centre for one camera at one
// output resolution to the crop the phone's HAL will actually apply, using the
// stored empirical calibration for the phone's model. Backs the zoom-rect
// picker's predicted-crop overlay.
func (a *App) ComputeEffectiveRect(
	phoneID, cameraID string, width, height int, zoom, centerX, centerY float64,
) (calibration.EffectiveRectResult, error) {
	phone, err := a.store.GetPhone(phoneID)
	if err != nil {
		return calibration.EffectiveRectResult{}, err
	}
	key := calibration.ModelKey(phone.Manufacturer, phone.Model)
	result, _, err := calibration.Load(a.store, key)
	if err != nil {
		return calibration.EffectiveRectResult{}, fmt.Errorf("no calibration for this model: %w", err)
	}
	return calibration.EffectiveRect(result, cameraID, width, height, zoom, centerX, centerY)
}

// ---- Gallery / Trash ----
//
// The UX says "clip" but a clip is a group: one gallery item per contiguous
// run of segments (see internal/dbstore + internal/syncer). ClipView carries
// the aggregate span/size plus the ordered Segments the player walks end to
// end; SegmentView is one file within it.

type SegmentView struct {
	Filename    string `json:"filename"`
	VideoURL    string `json:"videoUrl"`
	DurationMs  int64  `json:"durationMs"`
	CreatedAtMs int64  `json:"createdAtMs"`
}

type ClipView struct {
	PhoneID      string        `json:"phoneId"`
	PhoneName    string        `json:"phoneName"`
	ClipID       string        `json:"clipId"`
	State        string        `json:"state"`
	StartedAtMs  int64         `json:"startedAtMs"`
	EndedAtMs    int64         `json:"endedAtMs"`
	DurationMs   int64         `json:"durationMs"` // wall-clock span ended-started
	SizeBytes    int64         `json:"sizeBytes"`
	ThumbnailURL string        `json:"thumbnailUrl"`
	HasThumbnail bool          `json:"hasThumbnail"`
	Watched      bool          `json:"watched"` // played in the gallery since sync last added footage
	Segments     []SegmentView `json:"segments"`
}

// ListClips returns active clips for the aggregate Gallery, optionally
// filtered to one phone (phoneID == "" means every phone, i.e. the "All"
// chip).
func (a *App) ListClips(phoneID string) ([]ClipView, error) {
	return a.listClipsByState(phoneID, dbstore.ClipActive)
}

// ListTrash returns trashed clips across every phone (Trash has no
// phone-filter chip row per docs/design/decisions/0012-ux-shape.md).
func (a *App) ListTrash() ([]ClipView, error) {
	return a.listClipsByState("", dbstore.ClipTrashed)
}

func (a *App) listClipsByState(phoneID string, state dbstore.ClipState) ([]ClipView, error) {
	clips, err := a.store.ListClips(phoneID, state)
	if err != nil {
		return nil, err
	}
	// Cache phone names to avoid one DB round-trip per clip.
	names := make(map[string]string)
	out := make([]ClipView, len(clips))
	for i, c := range clips {
		name, ok := names[c.PhoneID]
		if !ok {
			if p, err := a.store.GetPhone(c.PhoneID); err == nil {
				name = p.Name
			} else {
				name = c.PhoneID
			}
			names[c.PhoneID] = name
		}

		segs, err := a.store.ListSegmentsForClip(c.ID)
		if err != nil {
			return nil, err
		}
		segViews := make([]SegmentView, len(segs))
		for j, s := range segs {
			segViews[j] = SegmentView{
				Filename:    s.Filename,
				VideoURL:    archiveURL(c.PhoneID, s.Filename),
				DurationMs:  s.DurationMs,
				CreatedAtMs: s.CreatedAtMs,
			}
		}

		cv := ClipView{
			PhoneID: c.PhoneID, PhoneName: name, ClipID: c.ID, State: string(c.State),
			StartedAtMs: c.StartedAtMs, EndedAtMs: c.EndedAtMs,
			DurationMs: c.EndedAtMs - c.StartedAtMs, SizeBytes: c.SizeBytes,
			Watched:  c.WatchedAtMs != 0,
			Segments: segViews,
		}
		// Thumbnail is the first segment's <filename>.jpg.
		if len(segs) > 0 {
			cv.ThumbnailURL = archiveURL(c.PhoneID, segs[0].Filename+".jpg")
			cv.HasThumbnail = segs[0].ThumbnailPath != ""
		}
		out[i] = cv
	}
	return out, nil
}

func archiveURL(phoneID, name string) string {
	return "/archive/" + phoneID + "/" + name
}

// MarkClipWatched records that the gallery started playing a clip. Idempotent: only the
// first play is stored.
func (a *App) MarkClipWatched(phoneID, clipID string) error {
	return a.store.MarkClipWatched(phoneID, clipID, dbstore.NowMs())
}

// TrashClip: active -> trashed (segment files stay on disk, restorable).
func (a *App) TrashClip(phoneID, clipID string) error {
	return a.store.SetClipState(phoneID, clipID, dbstore.ClipTrashed)
}

// RestoreClip: trashed -> active.
func (a *App) RestoreClip(phoneID, clipID string) error {
	return a.store.SetClipState(phoneID, clipID, dbstore.ClipActive)
}

// DeleteClipPermanently: trashed -> purged. Deletes every segment's on-disk
// file, thumbnail and area of interest immediately (permanent-on-disk right away per
// docs/design/decisions/0006-segments-clips-and-tombstones.md) but keeps the DB rows as tombstones — the segment rows stop resync from
// resurrecting the files until the syncer's eviction probe confirms the phone
// no longer has them, and drops the tombstones.
func (a *App) DeleteClipPermanently(phoneID, clipID string) error {
	segs, err := a.store.ListSegmentsForClip(clipID)
	if err != nil {
		return err
	}
	for _, s := range segs {
		if s.LocalPath != "" {
			if err := removeIfExists(a.dirs.ArchivePath(s.LocalPath)); err != nil {
				log.Printf("delete segment file: %v", err)
			}
			if err := removeIfExists(a.dirs.ArchivePath(s.LocalPath) + syncer.AOISuffix); err != nil {
				log.Printf("delete segment area of interest: %v", err)
			}
		}
		if s.ThumbnailPath != "" {
			if err := removeIfExists(a.dirs.ArchivePath(s.ThumbnailPath)); err != nil {
				log.Printf("delete segment thumbnail: %v", err)
			}
		}
	}
	return a.store.SetClipState(phoneID, clipID, dbstore.ClipPurged)
}

// EmptyTrash purges every trashed clip (bulk version of DeleteClipPermanently).
func (a *App) EmptyTrash() (int, error) {
	clips, err := a.store.ListClips("", dbstore.ClipTrashed)
	if err != nil {
		return 0, err
	}
	for _, c := range clips {
		if err := a.DeleteClipPermanently(c.PhoneID, c.ID); err != nil {
			log.Printf("empty trash: %v", err)
		}
	}
	return len(clips), nil
}

// ---- Unpair / force-unpair ----

type UnpairResult struct {
	OK      bool   `json:"ok"`
	Outcome string `json:"outcome"` // "ok" | "needs_confirmation" | "unreachable" | "revoke_failed" | "other"
	// UnsyncedCount is meaningful only with outcome "needs_confirmation".
	UnsyncedCount int    `json:"unsyncedCount"`
	Message       string `json:"message,omitempty"`
}

func unpairResult(r unpair.Result) UnpairResult {
	out := UnpairResult{UnsyncedCount: r.UnsyncedCount, Message: r.Message}
	switch r.Outcome {
	case unpair.OutcomeOK:
		out.OK, out.Outcome = true, "ok"
	case unpair.OutcomeNeedsConfirmation:
		out.Outcome = "needs_confirmation"
	case unpair.OutcomeUnreachable:
		out.Outcome = "unreachable"
	case unpair.OutcomeRevokeFailed:
		out.Outcome = "revoke_failed"
	default:
		out.Outcome = "other"
	}
	return out
}

// UnpairPhone is the safe unpair path (docs/design/decisions/0003-pairing-and-unpairing.md). With
// confirmed=false it first checks for clips the phone still has that we never
// archived and returns outcome "needs_confirmation" (changing nothing) if
// there are any; call again with confirmed=true to proceed. It removes the
// local pairing only after the phone's token is actually revoked. Already-
// archived clips are kept.
func (a *App) UnpairPhone(phoneID string, confirmed bool) UnpairResult {
	ctx, cancel := context.WithTimeout(a.ctxOrBackground(), 20*time.Second)
	defer cancel()
	res, _ := unpair.Unpair(ctx, a.store, phoneID, confirmed)
	return unpairResult(res)
}

// ForceUnpairPhone removes the local pairing regardless of whether the phone
// can be reached or its token revoked. Best-effort revoke attempt; no
// unsynced-clips check (the phone may be unreachable). Needs a more
// deliberate confirmation in the UI than plain Unpair.
func (a *App) ForceUnpairPhone(phoneID string) UnpairResult {
	ctx, cancel := context.WithTimeout(a.ctxOrBackground(), 20*time.Second)
	defer cancel()
	res, _ := unpair.Force(ctx, a.store, phoneID)
	return unpairResult(res)
}

// ---- Window / app lifecycle (tray integration) ----

// ShowWindow is called from the tray's "Open" item.
func (a *App) ShowWindow() {
	if a.ctx != nil {
		wailsRuntime.WindowShow(a.ctx)
		wailsRuntime.WindowUnminimise(a.ctx)
	}
}

// RequestQuit is called both from a frontend "Quit" affordance and from the
// tray's "Quit" item — actually tears everything down rather than just
// hiding the window.
func (a *App) RequestQuit() {
	// Idempotent: a repeated Quit (the tray retrying a stalled one) only asks
	// Wails to quit again; sync is stopped once.
	a.quitOnce.Do(func() {
		a.quitting = true
		if a.syncMgr != nil {
			a.syncMgr.Stop()
		}
	})
	if a.ctx != nil {
		wailsRuntime.Quit(a.ctx)
	}
}

// IsQuitting reports whether a real quit is underway, so main.go's
// OnBeforeClose handler knows whether to hide-to-tray or let the window
// actually close.
func (a *App) IsQuitting() bool {
	return a.quitting
}

func removeIfExists(path string) error {
	err := os.Remove(path)
	if err != nil && os.IsNotExist(err) {
		return nil
	}
	return err
}
