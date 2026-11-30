package phoneaddr

import (
	"net/netip"
	"testing"
)

func TestKindOfIP(t *testing.T) {
	// This computer on the Wi-Fi at 172.20.1.11/16, as the dev PC is.
	local := []netip.Prefix{netip.MustParsePrefix("172.20.0.0/16")}
	for _, c := range []struct {
		ip   string
		want Kind
	}{
		{"172.20.5.184", KindLAN},     // a phone on the same Wi-Fi
		{"127.0.0.1", KindLAN},        // loopback
		{"::1", KindLAN},              //
		{"192.168.1.87", KindPrivate}, // private, but a network this computer isn't on
		{"10.0.0.5", KindPrivate},
		{"169.254.3.4", KindPrivate},
		{"100.93.170.16", KindTailscale}, // pixel-7-pro.tail5dc021.ts.net
		{"fd7a:115c:a1e0::1234", KindTailscale},
		{"fd00::1", KindPrivate}, // other unique-local IPv6
		{"8.8.8.8", KindInternet},
		{"100.63.255.255", KindInternet}, // just below Tailscale's range
		{"::ffff:172.20.5.184", KindLAN}, // IPv4-mapped
	} {
		if got := kindOfIP(netip.MustParseAddr(c.ip), local); got != c.want {
			t.Errorf("%s: %s, want %s", c.ip, got, c.want)
		}
	}
}

func TestCheapestReachable(t *testing.T) {
	// The user listed Tailscale first; the LAN answers too, so it wins.
	kinds := []Kind{KindTailscale, KindLAN, KindPrivate}
	if got := Cheapest(kinds, []Reach{ReachOK, ReachOK, ReachOK}); got != 1 {
		t.Errorf("all answer: %d, want the LAN (1)", got)
	}
	if got := Cheapest(kinds, []Reach{ReachOK, ReachUnreachable, ReachOK}); got != 2 {
		t.Errorf("LAN down: %d, want the private network (2)", got)
	}
	if got := Cheapest(kinds, []Reach{ReachOK, ReachUnreachable, ReachWrongPhone}); got != 0 {
		t.Errorf("only Tailscale answers as this phone: %d, want 0", got)
	}
	if got := Cheapest(kinds, []Reach{ReachUnreachable, ReachError, ReachUnreachable}); got != -1 {
		t.Errorf("none answer: %d, want -1", got)
	}
	// Equally cheap: the user's order decides.
	if got := Cheapest([]Kind{KindTailscale, KindLAN, KindLAN}, []Reach{ReachOK, ReachOK, ReachOK}); got != 1 {
		t.Errorf("two LAN addresses: %d, want the first listed (1)", got)
	}
	if !KindLAN.Cheaper(KindTailscale) || KindTailscale.Cheaper(KindLAN) || KindLAN.Cheaper(KindLAN) {
		t.Error("Cheaper is not a strict order")
	}
}
