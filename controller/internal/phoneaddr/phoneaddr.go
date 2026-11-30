// Package phoneaddr keeps a paired phone reachable when its address changes:
// checking that an address still reaches the phone, and moving a phone that
// stopped answering onto another of its known addresses.
//
// A phone can answer at several addresses (wifi and a VPN, say), and DHCP can
// move it. Its identity is its bearer token, never an address (see
// docs/design/decisions/0003-pairing-and-unpairing.md): an address reaches the
// phone exactly when the phone there accepts this controller's token.
//
// Of the addresses that reach a phone, the cheapest is used: one on this
// computer's own network before a routed private one, before Tailscale, before
// the internet (see Kind). Tailscale reaches a phone that's off the LAN, but on
// the LAN it costs the phone CPU (it encrypts every byte in software) and,
// when its direct path fails, a detour through a relay. So a phone that failed
// over to a dearer address is moved back once a cheaper one answers again
// (Improve).
package phoneaddr

import (
	"context"
	"errors"
	"log"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"time"

	"panopticon-controller/internal/dbstore"
	"panopticon-controller/internal/phoneapi"
)

// probeTimeout bounds one address check. Shorter than phoneapi's metadata
// timeout: a LAN phone that's there answers in milliseconds, and failover
// probes run inside a sync tick.
const probeTimeout = 3 * time.Second

// resolveTimeout bounds looking up an address's host to tell its Kind.
const resolveTimeout = 2 * time.Second

// Reach is what checking one address found.
type Reach string

const (
	ReachOK          Reach = "ok"
	ReachUnreachable Reach = "unreachable"
	// ReachWrongPhone means something answered but refused this phone's
	// token: another phone, or one that has since revoked this controller.
	ReachWrongPhone Reach = "wrong_phone"
	// ReachError is any other answer (an HTTP error, a non-phone server).
	ReachError Reach = "error"
)

// Kind is the sort of network an address reaches the phone over, cheapest
// first. A host name is the Kind of the cheapest address it resolves to.
type Kind string

const (
	// KindLAN: on a network this computer is directly on (or loopback).
	KindLAN Kind = "lan"
	// KindPrivate: a private address on some other, routed network.
	KindPrivate Kind = "private"
	// KindTailscale: a Tailscale address (100.64.0.0/10, fd7a:115c:a1e0::/48),
	// as its MagicDNS names resolve to.
	KindTailscale Kind = "tailscale"
	// KindInternet: a public address.
	KindInternet Kind = "internet"
	// KindUnknown: the host doesn't resolve (right now).
	KindUnknown Kind = "unknown"
)

var kindCost = map[Kind]int{KindLAN: 0, KindPrivate: 1, KindTailscale: 2, KindInternet: 3, KindUnknown: 4}

// Cheaper reports whether a costs less than b.
func (a Kind) Cheaper(b Kind) bool { return kindCost[a] < kindCost[b] }

var (
	tailscaleV4 = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleV6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// kindOfIP sorts one address, given the networks this computer is on.
func kindOfIP(ip netip.Addr, local []netip.Prefix) Kind {
	ip = ip.Unmap()
	switch {
	case ip.IsLoopback():
		return KindLAN
	// Before the private check: Tailscale's IPv6 range sits inside fc00::/7.
	case tailscaleV4.Contains(ip) || tailscaleV6.Contains(ip):
		return KindTailscale
	}
	for _, p := range local {
		if p.Contains(ip) {
			return KindLAN
		}
	}
	if ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return KindPrivate
	}
	return KindInternet
}

// localNetworks lists the networks this computer's interfaces are on, but not
// Tailscale's own: its address is a host route, not a network the phone shares.
func localNetworks() []netip.Prefix {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Prefix
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(n.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		if ip.IsLoopback() || tailscaleV4.Contains(ip) || tailscaleV6.Contains(ip) {
			continue
		}
		ones, _ := n.Mask.Size()
		out = append(out, netip.PrefixFrom(ip, ones).Masked())
	}
	return out
}

// lookupKind resolves baseURL's host and sorts it.
func lookupKind(ctx context.Context, baseURL string) Kind {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" {
		return KindUnknown
	}
	local := localNetworks()
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		return kindOfIP(ip, local)
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	if err != nil || len(ips) == 0 {
		return KindUnknown
	}
	best := KindUnknown
	for _, ip := range ips {
		if k := kindOfIP(ip, local); k.Cheaper(best) {
			best = k
		}
	}
	return best
}

var (
	kindMu sync.RWMutex
	kindOf = lookupKind
)

// SetKindFunc replaces how an address's Kind is told, returning a func that
// restores the real one. For tests, whose fake phones all sit on loopback.
func SetKindFunc(f func(ctx context.Context, baseURL string) Kind) (restore func()) {
	kindMu.Lock()
	prev := kindOf
	kindOf = f
	kindMu.Unlock()
	return func() {
		kindMu.Lock()
		kindOf = prev
		kindMu.Unlock()
	}
}

// KindOf tells which Kind of network baseURL reaches.
func KindOf(ctx context.Context, baseURL string) Kind {
	kindMu.RLock()
	f := kindOf
	kindMu.RUnlock()
	return f(ctx, baseURL)
}

// Kinds tells every address's Kind, concurrently, in addresses' order.
func Kinds(ctx context.Context, addresses []string) []Kind {
	out := make([]Kind, len(addresses))
	var wg sync.WaitGroup
	for i, a := range addresses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = KindOf(ctx, a)
		}()
	}
	wg.Wait()
	return out
}

// byCost is the indices of kinds, cheapest first; the user's order (the
// index) breaks ties.
func byCost(kinds []Kind) []int {
	idx := make([]int, len(kinds))
	for i := range idx {
		idx[i] = i
	}
	slices.SortStableFunc(idx, func(a, b int) int { return kindCost[kinds[a]] - kindCost[kinds[b]] })
	return idx
}

// Cheapest is the index of the cheapest address whose reach is ok, or -1.
func Cheapest(kinds []Kind, reach []Reach) int {
	for _, i := range byCost(kinds) {
		if reach[i] == ReachOK {
			return i
		}
	}
	return -1
}

// Check asks the phone at baseURL for its device identity with token.
func Check(ctx context.Context, baseURL, token string) Reach {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	_, err := phoneapi.New(baseURL, token).Device(ctx)
	switch {
	case err == nil:
		return ReachOK
	case errors.Is(err, phoneapi.ErrUnreachable):
		return ReachUnreachable
	case errors.Is(err, phoneapi.ErrUnauthorized):
		return ReachWrongPhone
	default:
		return ReachError
	}
}

// CheckAll checks every address concurrently, results in addresses' order.
func CheckAll(ctx context.Context, addresses []string, token string) []Reach {
	out := make([]Reach, len(addresses))
	var wg sync.WaitGroup
	for i, a := range addresses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = Check(ctx, a, token)
		}()
	}
	wg.Wait()
	return out
}

// Failover is for a phone that didn't answer at its BaseURL: it checks the
// phone's other known addresses and, if one reaches it, makes the cheapest
// that does the address in use. It returns the phone as stored afterwards and
// whether the address changed.
func Failover(ctx context.Context, store *dbstore.Store, phone dbstore.Phone) (dbstore.Phone, bool) {
	addresses, err := store.PhoneAddresses(phone.ID)
	if err != nil {
		log.Printf("phoneaddr[%s]: list addresses: %v", phone.ID, err)
		return phone, false
	}
	others := slices.DeleteFunc(slices.Clone(addresses), func(a string) bool { return a == phone.BaseURL })
	if len(others) == 0 {
		return phone, false
	}
	return switchToCheapest(ctx, store, phone, others, Kinds(ctx, others), phone.BaseURL+" not answering")
}

// Improve is for a phone that is answering: if it has addresses cheaper than
// the one in use, it checks them and moves the phone to the cheapest that
// reaches it - back to the LAN, say, after a blip failed it over to
// Tailscale. It returns the phone as stored afterwards and whether the address
// changed. With nothing cheaper known, it checks nothing.
func Improve(ctx context.Context, store *dbstore.Store, phone dbstore.Phone) (dbstore.Phone, bool) {
	addresses, err := store.PhoneAddresses(phone.ID)
	if err != nil {
		log.Printf("phoneaddr[%s]: list addresses: %v", phone.ID, err)
		return phone, false
	}
	kinds := Kinds(ctx, addresses)
	current := KindOf(ctx, phone.BaseURL)
	var cheaper []string
	var cheaperKinds []Kind
	for i, a := range addresses {
		if a != phone.BaseURL && kinds[i].Cheaper(current) {
			cheaper = append(cheaper, a)
			cheaperKinds = append(cheaperKinds, kinds[i])
		}
	}
	if len(cheaper) == 0 {
		return phone, false
	}
	return switchToCheapest(ctx, store, phone, cheaper, cheaperKinds, "a cheaper address than "+phone.BaseURL+" ("+string(current)+") answers")
}

// switchToCheapest checks candidates and makes the cheapest that reaches the
// phone its address in use.
func switchToCheapest(ctx context.Context, store *dbstore.Store, phone dbstore.Phone, candidates []string, kinds []Kind, why string) (dbstore.Phone, bool) {
	i := Cheapest(kinds, CheckAll(ctx, candidates, phone.Token))
	if i < 0 {
		return phone, false
	}
	if err := store.SetPhoneActiveAddress(phone.ID, candidates[i]); err != nil {
		log.Printf("phoneaddr[%s]: switch to %s: %v", phone.ID, candidates[i], err)
		return phone, false
	}
	log.Printf("phoneaddr[%s]: %s, switched to %s (%s)", phone.ID, why, candidates[i], kinds[i])
	phone.BaseURL = candidates[i]
	return phone, true
}
