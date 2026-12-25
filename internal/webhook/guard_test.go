package webhook

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
)

func TestNonPublicReason(t *testing.T) {
	tests := []struct {
		ip   string
		want string // "" = public
	}{
		// Public.
		{"1.1.1.1", ""},
		{"8.8.8.8", ""},
		{"93.184.216.34", ""},
		{"9.255.255.255", ""},
		{"11.0.0.0", ""},
		{"100.63.255.255", ""},
		{"100.128.0.0", ""},
		{"126.255.255.255", ""},
		{"128.0.0.0", ""},
		{"169.253.255.255", ""},
		{"169.255.0.0", ""},
		{"172.15.255.255", ""},
		{"172.32.0.0", ""},
		{"192.167.255.255", ""},
		{"192.169.0.0", ""},
		{"223.255.255.255", ""},
		{"2606:4700:4700::1111", ""},
		{"2a00:1450:4001:81b::200e", ""},
		{"::ffff:8.8.8.8", ""},
		{"64:ff9b::808:808", ""}, // NAT64 of 8.8.8.8

		// IPv4 special-purpose ranges, at both edges.
		{"0.0.0.0", "unspecified"},
		{"0.255.255.255", "unspecified"},
		{"10.0.0.0", "private"},
		{"10.255.255.255", "private"},
		{"100.64.0.0", "carrier-grade NAT"},
		{"100.127.255.255", "carrier-grade NAT"},
		{"127.0.0.1", "loopback"},
		{"127.255.255.255", "loopback"},
		{"169.254.0.0", "link-local"},
		{"169.254.169.254", "link-local"}, // cloud metadata
		{"172.16.0.0", "private"},
		{"172.31.255.255", "private"},
		{"192.0.0.1", "reserved"},
		{"192.0.2.1", "documentation"},
		{"192.88.99.1", "reserved"},
		{"192.168.0.0", "private"},
		{"192.168.255.255", "private"},
		{"198.18.0.0", "benchmarking"},
		{"198.19.255.255", "benchmarking"},
		{"198.51.100.1", "documentation"},
		{"203.0.113.1", "documentation"},
		{"224.0.0.1", "multicast"},
		{"239.255.255.255", "multicast"},
		{"240.0.0.0", "reserved"},
		{"255.255.255.255", "reserved"}, // broadcast

		// IPv6.
		{"::", "unspecified"},
		{"::1", "loopback"},
		{"fc00::1", "private"},
		{"fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", "private"},
		{"fe80::1", "link-local"},
		{"fe80::1%eth0", "link-local"},
		{"febf::1", "link-local"},
		{"fec0::1", "site-local"},
		{"ff02::1", "multicast"},
		{"ff0e::1", "multicast"},
		{"2001:db8::1", "documentation"},
		{"3fff::1", "documentation"},
		{"100::1", "reserved"},  // discard-only
		{"4000::1", "reserved"}, // outside global unicast
		{"64:ff9b:1::1", "reserved"},

		// IPv4 carried in IPv6.
		{"::ffff:127.0.0.1", "loopback"},
		{"::ffff:10.0.0.1", "private"},
		{"::ffff:169.254.169.254", "link-local"},
		{"::ffff:0.0.0.0", "unspecified"},
		{"::127.0.0.1", "IPv4-compatible"},
		{"::8.8.8.8", "IPv4-compatible"},
		{"64:ff9b::7f00:1", "loopback"},      // NAT64 of 127.0.0.1
		{"64:ff9b::a9fe:a9fe", "link-local"}, // NAT64 of 169.254.169.254
		{"64:ff9b::c0a8:1", "private"},       // NAT64 of 192.168.0.1
		{"2002:7f00:1::1", "6to4"},           // 6to4 of 127.0.0.1
		{"2002:808:808::1", "6to4"},          // refused whole, even for a public IPv4
		{"2001:0:7f00:1::1", "reserved"},     // Teredo
		{"2001:20::1", "reserved"},           // ORCHIDv2
	}
	for _, tt := range tests {
		ip, err := netip.ParseAddr(tt.ip)
		if err != nil {
			t.Fatalf("bad test address %q: %v", tt.ip, err)
		}
		if got := nonPublicReason(ip); got != tt.want {
			t.Errorf("nonPublicReason(%s) = %q, want %q", tt.ip, got, tt.want)
		}
	}
	if got := nonPublicReason(netip.Addr{}); got == "" {
		t.Error("the zero Addr must not be public")
	}
}

func TestDialGuardRefusesAddressesOfThisMachine(t *testing.T) {
	g := dialGuard{interfaceAddrs: func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("8.8.4.4"), Mask: net.CIDRMask(24, 32)}, // 16-byte form
			&net.IPAddr{IP: net.ParseIP("2606:4700::1")},
		}, nil
	}}
	for _, ip := range []string{"8.8.4.4", "::ffff:8.8.4.4", "2606:4700::1"} {
		err := g.check(netip.MustParseAddr(ip))
		if err == nil || !strings.Contains(err.Error(), "an address of this machine") {
			t.Errorf("check(%s) = %v, want a refusal naming this machine", ip, err)
		}
	}
	// Only the interface's own address, not its subnet.
	for _, ip := range []string{"8.8.4.5", "2606:4700::2"} {
		if err := g.check(netip.MustParseAddr(ip)); err != nil {
			t.Errorf("check(%s) = %v, want allowed", ip, err)
		}
	}
	if err := g.check(netip.MustParseAddr("127.0.0.1")); err == nil || !strings.Contains(err.Error(), "(loopback)") {
		t.Errorf("check(127.0.0.1) = %v, want a loopback refusal", err)
	}
}

func TestDialGuardFailsClosed(t *testing.T) {
	g := dialGuard{interfaceAddrs: func() ([]net.Addr, error) { return nil, errors.New("boom") }}
	if err := g.check(netip.MustParseAddr("8.8.8.8")); err == nil {
		t.Error("a public address was allowed although this machine's addresses could not be listed")
	}
	if err := g.control("tcp", "example.com:80", nil); err == nil {
		t.Error("control allowed an address that is not an IP literal")
	}
}

// hitCounter is a server on loopback that counts the requests reaching it.
func hitCounter(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("internal secret"))
	}))
	t.Cleanup(ts.Close)
	return ts, &hits
}

func TestPublicOnlyWebhookCannotReachLoopback(t *testing.T) {
	ts, hits := hitCounter(t)
	port := ts.URL[strings.LastIndex(ts.URL, ":"):]

	// Every spelling ends in a connect to a loopback address.
	for _, host := range []string{
		"127.0.0.1", "localhost", "localhost.", "[::ffff:127.0.0.1]", "[::1]", "0.0.0.0", "[::]",
	} {
		t.Run(host, func(t *testing.T) {
			s := New(10)
			rec := s.dispatch("http", "m1", config.Webhook{
				URL: "http://" + host + port + "/api/fault/http", Source: "reg.example/acme/pay",
				PublicOnly: true, Retries: 3, RetryDelay: config.Duration{Duration: time.Millisecond},
			}, engine.RequestContext{})

			if !strings.HasPrefix(rec.Error, "blocked: webhook of pack reg.example/acme/pay may not connect to ") {
				t.Errorf("Error = %q, want a blocked: refusal naming the pack", rec.Error)
			}
			if !strings.Contains(rec.Error, "allow: [webhooks, local-network]") {
				t.Errorf("Error = %q, want the hint on how to allow it", rec.Error)
			}
			if rec.StatusCode != 0 || rec.ResponseBody != "" {
				t.Errorf("a blocked attempt recorded a response: %d %q", rec.StatusCode, rec.ResponseBody)
			}
			if rec.Source != "reg.example/acme/pay" {
				t.Errorf("Source = %q", rec.Source)
			}
			if n := len(s.History().All()); n != 1 {
				t.Errorf("%d attempts recorded, want 1: a refusal is not retried", n)
			}
		})
	}
	// Shorthand, decimal and octal spellings of 127.0.0.1. Whether they
	// name an address at all is up to the resolver (Go's own says "no such
	// host", the C library's says 127.0.0.1); either way nothing is
	// delivered, because what is judged is the address being connected to.
	for _, host := range []string{"127.1", "2130706433", "0177.0.0.1"} {
		rec := New(10).dispatch("http", "m1", config.Webhook{URL: "http://" + host + port, Source: "h/n/p", PublicOnly: true}, engine.RequestContext{})
		if rec.Error == "" || rec.StatusCode != 0 || rec.ResponseBody != "" {
			t.Errorf("%s: record = %+v, want an undelivered webhook", host, rec)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("%d requests reached the loopback server", n)
	}

	// The exact wording, for the plain case.
	rec := New(10).dispatch("http", "m1", config.Webhook{URL: ts.URL, Source: "h/n/p", PublicOnly: true}, engine.RequestContext{})
	want := "blocked: webhook of pack h/n/p may not connect to 127.0.0.1 (loopback); allow it with allow: [webhooks, local-network] on the pack's entry in packs:"
	if rec.Error != want {
		t.Errorf("Error = %q\n       want %q", rec.Error, want)
	}
}

func TestWebhookWithoutPublicOnlyStillReachesLoopback(t *testing.T) {
	ts, hits := hitCounter(t)
	s := New(10)
	// A pack that was allowed local-network: Source set, PublicOnly not.
	rec := s.dispatch("http", "m1", config.Webhook{URL: ts.URL, Source: "h/n/p"}, engine.RequestContext{})
	if rec.Error != "" || rec.StatusCode != http.StatusOK || rec.ResponseBody != "internal secret" {
		t.Errorf("record = %+v, want a delivered webhook", rec)
	}
	if rec.Source != "h/n/p" {
		t.Errorf("Source = %q, want h/n/p", rec.Source)
	}
	if rec := s.SendAdHoc(config.Webhook{URL: ts.URL}); rec.Error != "" || rec.StatusCode != http.StatusOK || rec.Source != "" {
		t.Errorf("ad hoc record = %+v, want a delivered webhook with no source", rec)
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("%d requests reached the server, want 2", n)
	}
}

// allowOnly is a dial control that lets one address through and applies the
// real policy to every other: it stands in for "a public server" in tests,
// which cannot reach one.
func allowOnly(addr string) func(string, string, syscall.RawConn) error {
	policy := dialGuard{interfaceAddrs: net.InterfaceAddrs}.control
	return func(network, address string, c syscall.RawConn) error {
		if address == addr {
			return nil
		}
		return policy(network, address, c)
	}
}

func TestPublicOnlyWebhookRedirectToLoopbackIsRefused(t *testing.T) {
	target, hits := hitCounter(t)
	var redirects atomic.Int32
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirects.Add(1)
		http.Redirect(w, r, target.URL+"/api/fault/http", http.StatusTemporaryRedirect)
	}))
	defer public.Close()

	s := New(10)
	s.publicClient = newPublicOnlyClient(allowOnly(public.Listener.Addr().String()))
	rec := s.dispatch("http", "m1", config.Webhook{
		URL: public.URL, Source: "h/n/p", PublicOnly: true,
		Retries: 2, RetryDelay: config.Duration{Duration: time.Millisecond},
	}, engine.RequestContext{})

	if redirects.Load() != 1 {
		t.Fatalf("the redirecting server saw %d requests, want 1 (test set-up, and no retry)", redirects.Load())
	}
	if !strings.HasPrefix(rec.Error, "blocked: webhook of pack h/n/p may not connect to 127.0.0.1 (loopback)") {
		t.Errorf("Error = %q, want the redirect hop refused", rec.Error)
	}
	if rec.StatusCode != 0 || rec.ResponseBody != "" {
		t.Errorf("a blocked attempt recorded a response: %d %q", rec.StatusCode, rec.ResponseBody)
	}
	if hits.Load() != 0 {
		t.Errorf("%d requests followed the redirect to loopback", hits.Load())
	}
	if n := len(s.History().All()); n != 1 {
		t.Errorf("%d attempts recorded, want 1", n)
	}
}

// A redirect between allowed addresses is still followed, and an allowed
// server's failure is still retried: only the refusal is special.
func TestPublicOnlyWebhookAllowedDestinationBehavesAsBefore(t *testing.T) {
	var calls atomic.Int32
	final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer final.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, final.URL, http.StatusTemporaryRedirect)
	}))
	defer first.Close()

	allowFirst, allowFinal := allowOnly(first.Listener.Addr().String()), allowOnly(final.Listener.Addr().String())
	s := New(10)
	s.publicClient = newPublicOnlyClient(func(network, address string, c syscall.RawConn) error {
		if allowFirst(network, address, c) == nil {
			return nil
		}
		return allowFinal(network, address, c)
	})
	rec := s.dispatch("http", "m1", config.Webhook{
		URL: first.URL, Source: "h/n/p", PublicOnly: true,
		Retries: 2, RetryDelay: config.Duration{Duration: time.Millisecond},
	}, engine.RequestContext{})

	if rec.Error != "" || rec.StatusCode != http.StatusOK || rec.ResponseBody != "ok" || rec.Attempt != 2 {
		t.Errorf("record = %+v, want 200 ok on attempt 2", rec)
	}
}

func TestPublicOnlyWebhookIgnoresProxyEnvironment(t *testing.T) {
	proxy, proxied := hitCounter(t)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	if tr := New(1).publicClient.Transport.(*http.Transport); tr.Proxy != nil {
		t.Error("the public-only transport has a proxy function")
	}
	// 192.0.2.1 is a documentation address: refused at connect, and never
	// handed to the proxy instead.
	rec := New(10).dispatch("http", "m1", config.Webhook{URL: "http://192.0.2.1/x", Source: "h/n/p", PublicOnly: true}, engine.RequestContext{})
	if !strings.Contains(rec.Error, "may not connect to 192.0.2.1 (documentation)") {
		t.Errorf("Error = %q, want a refusal of 192.0.2.1", rec.Error)
	}
	if proxied.Load() != 0 {
		t.Error("the request went to the environment's proxy")
	}
}

func TestPublicOnlyWebhookRefusesOtherSchemes(t *testing.T) {
	for _, u := range []string{"file:///etc/passwd", "ftp://example.com/x", "gopher://127.0.0.1:6379/_x", "unix:///var/run/docker.sock", "//example.com/x", "example.com/x"} {
		s := New(10)
		rec := s.dispatch("http", "m1", config.Webhook{
			URL: u, Source: "h/n/p", PublicOnly: true,
			Retries: 2, RetryDelay: config.Duration{Duration: time.Millisecond},
		}, engine.RequestContext{})
		if !strings.HasPrefix(rec.Error, "blocked: webhook of pack h/n/p may not use the URL scheme ") {
			t.Errorf("%s: Error = %q, want a scheme refusal", u, rec.Error)
		}
		if n := len(s.History().All()); n != 1 {
			t.Errorf("%s: %d attempts recorded, want 1", u, n)
		}
	}
	if err := checkScheme("https"); err != nil {
		t.Errorf("https refused: %v", err)
	}
}

func TestBlockedMessageWithoutSource(t *testing.T) {
	got := blockedMessage("", &blockedError{"may not x"})
	if got != "blocked: public-only webhook may not x" {
		t.Errorf("got %q", got)
	}
}
