package webhook

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// This file confines the webhooks of a mock pack to the public internet.
//
// A pack is third-party content. A webhook it carries is an outbound HTTP
// request this machine makes on the pack's behalf, templated with the data of
// whatever client request matched the mock — so, unconfined, it can drive the
// instance's own management API, reach services that are only reachable from
// this host or its network (cloud metadata, admin consoles, databases with an
// HTTP face), and carry client traffic to them. config.Webhook.PublicOnly
// marks such a webhook; the pack merge sets it unless the user allowed
// "local-network" for the pack.
//
// The check is made at connect time, on the address the socket is about to
// connect to (net.Dialer.Control), not on the URL. It therefore holds
// whatever the URL looks like and whatever the name resolves to at that
// moment: DNS names and DNS rebinding, "localhost.", alternate spellings of
// an IP ("127.1", "0x7f.1", "2130706433", "[::ffff:127.0.0.1]"), and every
// hop of a redirect chain all end in a connect to an address, and that is
// what is judged. The guarded client uses no proxy (a proxy would make the
// address being dialled the proxy's, not the destination's) and has its own
// connection pool (it can never reuse a connection the unguarded client
// opened).
//
// What is refused — see nonPublicReason for the exact ranges:
//   - every IPv4 special-purpose range: loopback, "this network" (0/8),
//     private (10/8, 172.16/12, 192.168/16), carrier-grade NAT (100.64/10),
//     link-local (169.254/16, which holds the cloud metadata address),
//     multicast, the reserved 240/4 with the broadcast address, and the
//     protocol-assignment, documentation and benchmarking ranges;
//   - IPv6 outside global unicast (2000::/3): unspecified, loopback,
//     unique-local (fc00::/7), link-local (fe80::/10), site-local, multicast,
//     the IPv4-compatible range (::/96) and everything else unallocated;
//   - an IPv4 address embedded in IPv6 is judged as that IPv4 address when
//     it is IPv4-mapped (::ffff:0:0/96) or NAT64 (64:ff9b::/96);
//   - inside global unicast: 2001::/23 (IETF protocol assignments, including
//     Teredo), 2001:db8::/32 (documentation), 2002::/16 (6to4) and
//     3fff::/20 (documentation). Teredo and 6to4 embed an IPv4 address and
//     are refused whole rather than decoded: nothing public is lost;
//   - any address assigned to an interface of this machine, whatever range
//     it is in — this is what keeps a pack off the instance's own listeners
//     when the host has a public address.
//
// What is NOT covered: a public address that a NAT, load balancer, tunnel or
// reverse proxy outside this machine forwards back to it or into its network;
// a NAT64 prefix other than the well-known one; and a public service that
// fetches a URL on request. The guard judges the address this machine
// connects to, nothing behind it.

// blockedError is the refusal of a PublicOnly webhook. Its text completes the
// sentence "webhook of pack X ...".
type blockedError struct{ msg string }

func (e *blockedError) Error() string { return e.msg }

// localNetworkHint tells the user how to lift an address refusal.
const localNetworkHint = "; allow it with allow: [webhooks, local-network] on the pack's entry in packs:"

// blockedMessage is the Record.Error of a refused webhook attempt.
func blockedMessage(source string, err *blockedError) string {
	who := "public-only webhook"
	if source != "" {
		who = "webhook of pack " + source
	}
	return "blocked: " + who + " " + err.msg
}

// checkScheme refuses every URL scheme but http and https. net/http accepts
// any scheme when building a request and leaves it to the transport to
// reject the ones it has no handler for; a PublicOnly webhook does not
// depend on which handlers happen to be registered.
func checkScheme(scheme string) *blockedError {
	if scheme == "http" || scheme == "https" {
		return nil
	}
	return &blockedError{fmt.Sprintf("may not use the URL scheme %q; only http and https are allowed", scheme)}
}

type reservedPrefix struct {
	prefix netip.Prefix
	reason string
}

// nonPublicV4 lists the IPv4 special-purpose ranges (IANA IPv4
// Special-Purpose Address Registry). Everything else in IPv4 is public.
var nonPublicV4 = []reservedPrefix{
	{netip.MustParsePrefix("0.0.0.0/8"), "unspecified"},
	{netip.MustParsePrefix("10.0.0.0/8"), "private"},
	{netip.MustParsePrefix("100.64.0.0/10"), "carrier-grade NAT"},
	{netip.MustParsePrefix("127.0.0.0/8"), "loopback"},
	{netip.MustParsePrefix("169.254.0.0/16"), "link-local"},
	{netip.MustParsePrefix("172.16.0.0/12"), "private"},
	{netip.MustParsePrefix("192.0.0.0/24"), "reserved"},
	{netip.MustParsePrefix("192.0.2.0/24"), "documentation"},
	{netip.MustParsePrefix("192.88.99.0/24"), "reserved"},
	{netip.MustParsePrefix("192.168.0.0/16"), "private"},
	{netip.MustParsePrefix("198.18.0.0/15"), "benchmarking"},
	{netip.MustParsePrefix("198.51.100.0/24"), "documentation"},
	{netip.MustParsePrefix("203.0.113.0/24"), "documentation"},
	{netip.MustParsePrefix("224.0.0.0/4"), "multicast"},
	{netip.MustParsePrefix("240.0.0.0/4"), "reserved"}, // includes 255.255.255.255
}

// nonPublicV6 names the IPv6 ranges worth a specific reason. An IPv6 address
// outside globalUnicastV6 is refused whether or not it is listed here.
var nonPublicV6 = []reservedPrefix{
	{netip.MustParsePrefix("::/128"), "unspecified"},
	{netip.MustParsePrefix("::1/128"), "loopback"},
	{netip.MustParsePrefix("::/96"), "IPv4-compatible"},
	{netip.MustParsePrefix("fc00::/7"), "private"},
	{netip.MustParsePrefix("fe80::/10"), "link-local"},
	{netip.MustParsePrefix("fec0::/10"), "site-local"},
	{netip.MustParsePrefix("ff00::/8"), "multicast"},
	{netip.MustParsePrefix("2001::/23"), "reserved"}, // includes Teredo 2001::/32
	{netip.MustParsePrefix("2001:db8::/32"), "documentation"},
	{netip.MustParsePrefix("2002::/16"), "6to4"},
	{netip.MustParsePrefix("3fff::/20"), "documentation"},
}

var (
	globalUnicastV6 = netip.MustParsePrefix("2000::/3")
	nat64           = netip.MustParsePrefix("64:ff9b::/96")
)

// nonPublicReason reports why ip is not an address on the public internet
// ("loopback", "private", ...), or "" when it is one. It is a pure function
// of the address: addresses of this machine are checked by dialGuard.
func nonPublicReason(ip netip.Addr) string {
	if !ip.IsValid() {
		return "invalid"
	}
	ip = ip.WithZone("").Unmap() // ::ffff:a.b.c.d is a.b.c.d
	if nat64.Contains(ip) {
		b := ip.As16()
		ip = netip.AddrFrom4([4]byte(b[12:]))
	}
	if ip.Is4() {
		return reasonIn(nonPublicV4, ip)
	}
	if reason := reasonIn(nonPublicV6, ip); reason != "" {
		return reason
	}
	if !globalUnicastV6.Contains(ip) {
		return "reserved"
	}
	return ""
}

func reasonIn(ranges []reservedPrefix, ip netip.Addr) string {
	for _, r := range ranges {
		if r.prefix.Contains(ip) {
			return r.reason
		}
	}
	return ""
}

// dialGuard decides whether a PublicOnly webhook may connect to an address.
type dialGuard struct {
	// interfaceAddrs lists the addresses of this machine. It is read on
	// every connect, so an interface that comes up later is covered.
	interfaceAddrs func() ([]net.Addr, error)
	// hint ends a refusal: how to lift it (localNetworkHint when empty).
	hint string
}

// PublicOnlyControl is the connect-time guard of PublicOnly webhooks as a
// net.Dialer.Control, for the other outbound traffic a pack may cause (its
// SNMP traps): it refuses a connect to any address that is not public, or
// that belongs to this machine, with an error that ends with hint (how to
// allow it). See the top of this file for what is refused.
func PublicOnlyControl(hint string) func(network, address string, c syscall.RawConn) error {
	return dialGuard{interfaceAddrs: net.InterfaceAddrs, hint: hint}.control
}

// check returns a *blockedError unless ip is a public address that does not
// belong to this machine. It fails closed: when the machine's addresses
// cannot be listed, nothing is allowed.
func (g dialGuard) check(ip netip.Addr) error {
	ip = ip.WithZone("").Unmap()
	if reason := nonPublicReason(ip); reason != "" {
		return g.refuse(ip, reason)
	}
	addrs, err := g.interfaceAddrs()
	if err != nil {
		return g.refuse(ip, "the addresses of this machine could not be listed: "+err.Error())
	}
	for _, a := range addrs {
		var local net.IP
		switch a := a.(type) {
		case *net.IPNet:
			local = a.IP
		case *net.IPAddr:
			local = a.IP
		}
		if l, ok := netip.AddrFromSlice(local); ok && l.Unmap() == ip {
			return g.refuse(ip, "an address of this machine")
		}
	}
	return nil
}

func (g dialGuard) refuse(ip netip.Addr, reason string) *blockedError {
	hint := g.hint
	if hint == "" {
		hint = localNetworkHint
	}
	return &blockedError{fmt.Sprintf("may not connect to %s (%s)%s", ip, reason, hint)}
}

// control is a net.Dialer.Control: it runs after name resolution, on each
// socket, with the literal address that socket is about to connect to.
func (g dialGuard) control(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return &blockedError{fmt.Sprintf("may not connect to %q: not an IP address", address)}
	}
	return g.check(ap.Addr())
}

// newPublicOnlyClient returns the HTTP client PublicOnly webhooks are sent
// with: every connection it opens passes check first.
//
// Redirects are followed, as they are for any other webhook (a receiver that
// answers http:// with a redirect to https:// is common). That is safe
// because the guard is on the connection, not the URL: every hop is a new
// connect and is checked like the first, so a public server that redirects
// to 127.0.0.1 gets a refusal, and net/http itself follows redirects to
// http and https only.
func newPublicOnlyClient(check func(network, address string, c syscall.RawConn) error) *http.Client {
	dialer := &net.Dialer{Timeout: defaultTimeout, KeepAlive: defaultTimeout, Control: check}
	return &http.Client{
		Timeout: defaultTimeout,
		Transport: &http.Transport{
			Proxy:                 nil, // never through a proxy: see the note at the top of the file
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		},
	}
}

// asBlocked reports the blockedError inside err, if any (the dialer and the
// HTTP client each wrap it).
func asBlocked(err error) (*blockedError, bool) {
	var b *blockedError
	ok := errors.As(err, &b)
	return b, ok
}
