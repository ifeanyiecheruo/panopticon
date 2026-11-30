package integrationtest

import (
	"context"
	"strings"
	"testing"
	"time"

	"panopticon-controller/internal/appdirs"
	"panopticon-controller/internal/dbstore"
	"panopticon-controller/internal/pairing"
	"panopticon-controller/internal/phoneaddr"
	"panopticon-controller/internal/syncer"
)

// deadAddress refuses connections near-instantly (see TestAddPhone_Unreachable).
const deadAddress = "http://127.0.0.1:1"

func TestPhoneAddr_CheckTellsWrongPhoneFromUnreachable(t *testing.T) {
	srv, _ := newFakePhoneServer(t, "GOOD-CODE")
	other, _ := newFakePhoneServer(t, "OTHER-CODE")
	store, _ := newTestStore(t)
	res, err := pairing.AddPhone(context.Background(), store, strings.TrimPrefix(srv.URL, "http://"), "GOOD-CODE")
	if err != nil {
		t.Fatalf("AddPhone: %v", err)
	}
	phone := mustGetPhone(t, store, res.PhoneID)

	got := phoneaddr.CheckAll(context.Background(), []string{srv.URL, other.URL, deadAddress}, phone.Token)
	want := []phoneaddr.Reach{phoneaddr.ReachOK, phoneaddr.ReachWrongPhone, phoneaddr.ReachUnreachable}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("address %d: %q, want %q", i, got[i], want[i])
		}
	}
}

// A phone whose address in use stopped answering is moved onto another of its
// known addresses by the sync loop, and syncs from there.
func TestPhoneAddr_SyncFailsOverToAnotherAddress(t *testing.T) {
	srv, fp := newFakePhoneServer(t, "GOOD-CODE")
	store, dirs := newTestStore(t)
	fp.segments = []fakeSegment{{filename: "seg_1.mp4", createdAtMs: time.Now().UnixMilli() - 5000, data: []byte("A")}}
	res, err := pairing.AddPhone(context.Background(), store, strings.TrimPrefix(srv.URL, "http://"), "GOOD-CODE")
	if err != nil {
		t.Fatalf("AddPhone: %v", err)
	}
	if err := store.SetPhoneAddresses(res.PhoneID, []string{deadAddress, srv.URL}, deadAddress); err != nil {
		t.Fatalf("SetPhoneAddresses: %v", err)
	}

	mgr := syncer.NewManager(store, dirs, 50*time.Millisecond, dbstore.GroupingGapMs, 50*time.Millisecond)
	mgr.Start()
	defer mgr.Stop()
	waitForSyncedSegments(t, store, res.PhoneID, 1)

	if phone := mustGetPhone(t, store, res.PhoneID); phone.BaseURL != srv.URL {
		t.Errorf("address in use = %q, want the one that answered (%q)", phone.BaseURL, srv.URL)
	}
}

func TestPhoneAddr_FailoverWithNowhereElseKeepsAddress(t *testing.T) {
	srv, _ := newFakePhoneServer(t, "GOOD-CODE")
	other, _ := newFakePhoneServer(t, "OTHER-CODE")
	store, _ := newTestStore(t)
	res, err := pairing.AddPhone(context.Background(), store, strings.TrimPrefix(srv.URL, "http://"), "GOOD-CODE")
	if err != nil {
		t.Fatalf("AddPhone: %v", err)
	}
	// The other address answers, but as a different phone: never a failover target.
	if err := store.SetPhoneAddresses(res.PhoneID, []string{deadAddress, other.URL}, deadAddress); err != nil {
		t.Fatalf("SetPhoneAddresses: %v", err)
	}
	phone, moved := phoneaddr.Failover(context.Background(), store, mustGetPhone(t, store, res.PhoneID))
	if moved || phone.BaseURL != deadAddress || mustGetPhone(t, store, res.PhoneID).BaseURL != deadAddress {
		t.Errorf("moved=%v to %q; want no move", moved, phone.BaseURL)
	}
}

// twoAddresses pairs a fake phone and lists it at two URLs that both reach it
// (127.0.0.1 and localhost), with the address in use set to inUse; kinds
// stands in for telling the URLs' networks apart, since both are loopback
// ("ip", "host", and "dead" for deadAddress).
func twoAddresses(t *testing.T, kinds map[string]phoneaddr.Kind, pick func(ip, host string) (addresses []string, inUse string)) (*dbstore.Store, string, string, string) {
	t.Helper()
	srv, fp := newFakePhoneServer(t, "GOOD-CODE")
	fp.segments = []fakeSegment{{filename: "seg_1.mp4", createdAtMs: time.Now().UnixMilli() - 5000, data: []byte("A")}}
	store, _ := newTestStore(t)
	res, err := pairing.AddPhone(context.Background(), store, strings.TrimPrefix(srv.URL, "http://"), "GOOD-CODE")
	if err != nil {
		t.Fatalf("AddPhone: %v", err)
	}
	ip := srv.URL
	host := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	addresses, inUse := pick(ip, host)
	if err := store.SetPhoneAddresses(res.PhoneID, addresses, inUse); err != nil {
		t.Fatalf("SetPhoneAddresses: %v", err)
	}
	t.Cleanup(phoneaddr.SetKindFunc(func(_ context.Context, a string) phoneaddr.Kind {
		if a == ip {
			return kinds["ip"]
		}
		if a == host {
			return kinds["host"]
		}
		if a == deadAddress {
			return kinds["dead"]
		}
		return phoneaddr.KindUnknown
	}))
	return store, res.PhoneID, ip, host
}

// Failing over picks the cheapest address that answers, not the first listed.
func TestPhoneAddr_FailoverPicksTheCheapest(t *testing.T) {
	kinds := map[string]phoneaddr.Kind{"ip": phoneaddr.KindLAN, "host": phoneaddr.KindTailscale}
	store, id, ip, _ := twoAddresses(t, kinds, func(ip, host string) ([]string, string) {
		return []string{deadAddress, host, ip}, deadAddress
	})
	phone, moved := phoneaddr.Failover(context.Background(), store, mustGetPhone(t, store, id))
	if !moved || phone.BaseURL != ip {
		t.Errorf("moved=%v to %q; want the LAN address %q", moved, phone.BaseURL, ip)
	}
}

// A phone that answers at a dearer address is moved back to a cheaper one
// that answers again - the LAN after a blip put it on Tailscale.
func TestPhoneAddr_ImproveMovesBackToTheLAN(t *testing.T) {
	kinds := map[string]phoneaddr.Kind{"ip": phoneaddr.KindLAN, "host": phoneaddr.KindTailscale}
	store, id, ip, _ := twoAddresses(t, kinds, func(ip, host string) ([]string, string) {
		return []string{host, ip}, host
	})
	phone, moved := phoneaddr.Improve(context.Background(), store, mustGetPhone(t, store, id))
	if !moved || phone.BaseURL != ip || mustGetPhone(t, store, id).BaseURL != ip {
		t.Errorf("moved=%v to %q; want the LAN address %q", moved, phone.BaseURL, ip)
	}
	// Already on the cheapest: nothing to do.
	if _, moved := phoneaddr.Improve(context.Background(), store, mustGetPhone(t, store, id)); moved {
		t.Error("moved off the cheapest address")
	}
}

// A cheaper address that doesn't answer leaves the phone where it is.
func TestPhoneAddr_ImproveKeepsAnAnsweringAddress(t *testing.T) {
	kinds := map[string]phoneaddr.Kind{"ip": phoneaddr.KindTailscale, "dead": phoneaddr.KindLAN}
	store, id, ip, _ := twoAddresses(t, kinds, func(ip, _ string) ([]string, string) {
		return []string{deadAddress, ip}, ip
	})
	if phone, moved := phoneaddr.Improve(context.Background(), store, mustGetPhone(t, store, id)); moved || phone.BaseURL != ip {
		t.Errorf("moved=%v to %q; want it kept at %q", moved, phone.BaseURL, ip)
	}
}

// The sync loop checks for a cheaper address on its own.
func TestPhoneAddr_SyncMovesBackToTheCheapest(t *testing.T) {
	kinds := map[string]phoneaddr.Kind{"ip": phoneaddr.KindLAN, "host": phoneaddr.KindTailscale}
	store, id, ip, _ := twoAddresses(t, kinds, func(ip, host string) ([]string, string) {
		return []string{host, ip}, host
	})
	dirs := appdirs.Dirs{Root: t.TempDir()}
	dirs.DataDir, dirs.ArchiveDir = dirs.Root, dirs.Root
	mgr := syncer.NewManager(store, dirs, 50*time.Millisecond, dbstore.GroupingGapMs, time.Hour)
	mgr.Start()
	defer mgr.Stop()
	deadline := time.Now().Add(5 * time.Second)
	for mustGetPhone(t, store, id).BaseURL != ip {
		if time.Now().After(deadline) {
			t.Fatalf("still at %q; want the LAN address %q", mustGetPhone(t, store, id).BaseURL, ip)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
