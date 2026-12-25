package httpserver_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/httpserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// startRecordingServer starts an HTTP mock server with record mode enabled
// against upstream, optionally persisting captured mocks to saveTo. It
// returns the server's base URL and the Server itself (for inspecting
// GetMocks() directly, since these tests don't wire up the Management API).
func startRecordingServer(t *testing.T, upstream, saveTo string, seed []config.HTTPMock) (string, *httpserver.Server) {
	t.Helper()
	base, srv, _ := startRecordingServerWithLog(t, upstream, saveTo, seed)
	return base, srv
}

func startRecordingServerWithLog(t *testing.T, upstream, saveTo string, seed []config.HTTPMock) (string, *httpserver.Server, *logger.Logger) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	cfg := &config.HTTPConfig{
		Enabled: true,
		Port:    port,
		Mocks:   seed,
		Record: &config.HTTPRecordConfig{
			Enabled: true,
			Target:  upstream,
			SaveTo:  saveTo,
		},
	}
	store := state.New()
	log := logger.New(100)
	srv := httpserver.New(cfg, store, scenarios.New(nil), log, nil)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForHTTP(t, base, 2*time.Second)
	return base, srv, log
}

func TestHTTPServer_RecordMode_ProxiesAndCaptures(t *testing.T) {
	var upstreamHits int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/widgets/42" {
			// Ignore incidental requests (e.g. the test helper's readiness
			// probe against "/") — only the path under test is counted.
			w.WriteHeader(http.StatusOK)
			return
		}
		upstreamHits++
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream", "yes")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":42,"name":"widget"}`))
	}))
	defer upstream.Close()

	saveTo := filepath.Join(t.TempDir(), "recorded.yaml")
	base, _ := startRecordingServer(t, upstream.URL, saveTo, nil)

	// First call: no mock matches, so it's proxied+captured.
	resp, err := http.Get(base + "/widgets/42")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if string(body) != `{"id":42,"name":"widget"}` {
		t.Fatalf("unexpected body: %s", body)
	}
	if got := resp.Header.Get("X-Upstream"); got != "yes" {
		t.Fatalf("expected upstream header to be relayed, got %q", got)
	}

	// Second call: should now be served from the captured mock, not the
	// upstream again.
	resp2, err := http.Get(base + "/widgets/42")
	if err != nil {
		t.Fatalf("second GET failed: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close() //nolint:errcheck
	if string(body2) != `{"id":42,"name":"widget"}` {
		t.Fatalf("unexpected replayed body: %s", body2)
	}
	if upstreamHits != 1 {
		t.Fatalf("expected exactly 1 upstream hit (second request should replay), got %d", upstreamHits)
	}

	// Verify it was persisted to disk.
	data, err := os.ReadFile(saveTo)
	if err != nil {
		t.Fatalf("expected saveTo file to exist: %v", err)
	}
	if !contains(string(data), "widgets/42") || !contains(string(data), "widget") {
		t.Fatalf("saved recording missing expected content:\n%s", data)
	}
}

func TestHTTPServer_RecordMode_DefaultsContentTypeWhenUpstreamOmitsIt(t *testing.T) {
	// recordAndServe copies the upstream's response headers verbatim into
	// the client-facing response; if the upstream genuinely sent no
	// Content-Type at all (unlike every realistic httptest.Server handler,
	// which would itself auto-sniff one via net/http's own server), Go's
	// net/http server serving mockly's own response would auto-sniff and
	// potentially promote an HTML-looking body to Content-Type: text/html
	// on the wire — defeating the nosniff/default-Content-Type hardening
	// applied to every other response-writing path in this file. Simulate a
	// true no-Content-Type upstream by hand-writing a raw response over a
	// hijacked connection (bypassing the upstream's own auto-sniffing too).
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/page" {
			w.WriteHeader(http.StatusOK)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("upstream ResponseWriter does not support hijacking")
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Fatalf("hijack: %v", err)
		}
		body := "<html><body>hi</body></html>"
		_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer upstream.Close()

	base, _ := startRecordingServer(t, upstream.URL, "", nil)

	resp, err := http.Get(base + "/page")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if ct := resp.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("want default Content-Type application/octet-stream when upstream omits it, got %q", ct)
	}
	if nosniff := resp.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Errorf("want X-Content-Type-Options: nosniff, got %q", nosniff)
	}
}

func TestHTTPServer_RecordMode_FallsBackTo404WhenUpstreamUnreachable(t *testing.T) {
	// Deliberately unreachable upstream (closed listener).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	unreachable := fmt.Sprintf("http://%s", ln.Addr().String())
	_ = ln.Close()

	base, _ := startRecordingServer(t, unreachable, "", nil)

	resp, err := http.Get(base + "/anything")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 fallback when upstream is unreachable, got %d", resp.StatusCode)
	}
}

func TestHTTPServer_RecordMode_ExistingMockTakesPrecedence(t *testing.T) {
	var upstreamHits int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/widgets/42" {
			upstreamHits++
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`"should not be used"`))
	}))
	defer upstream.Close()

	seed := []config.HTTPMock{{
		ID:       "hand-written",
		Request:  config.HTTPRequest{Method: "GET", Path: "/widgets/42"},
		Response: config.HTTPResponse{Status: 201, Body: config.NewHTTPBodyLiteral(`{"source":"hand-written"}`)},
	}}
	base, _ := startRecordingServer(t, upstream.URL, "", seed)

	resp, err := http.Get(base + "/widgets/42")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected hand-written mock (201) to take precedence, got %d", resp.StatusCode)
	}
	if string(body) != `{"source":"hand-written"}` {
		t.Fatalf("unexpected body: %s", body)
	}
	if upstreamHits != 0 {
		t.Fatalf("expected upstream never to be hit when a mock already matches, got %d hits", upstreamHits)
	}
}

func TestHTTPServer_RecordMode_ConcurrentRequestsDoNotDuplicate(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/widgets/racey" {
			w.WriteHeader(http.StatusOK)
			return
		}
		// Give concurrent requests time to race each other before any of
		// them finishes recording.
		time.Sleep(20 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"racey"}`))
	}))
	defer upstream.Close()

	saveTo := filepath.Join(t.TempDir(), "recorded.yaml")
	base, srv := startRecordingServer(t, upstream.URL, saveTo, nil)

	const concurrency = 10
	var wg sync.WaitGroup
	wg.Add(concurrency)
	for i := 0; i < concurrency; i++ {
		go func() {
			defer wg.Done()
			resp, err := http.Get(base + "/widgets/racey")
			if err != nil {
				t.Errorf("GET failed: %v", err)
				return
			}
			resp.Body.Close() //nolint:errcheck
		}()
	}
	wg.Wait()

	var raceyMocks int
	for _, m := range srv.GetMocks() {
		if m.Request.Path == "/widgets/racey" {
			raceyMocks++
		}
	}
	if raceyMocks != 1 {
		t.Fatalf("expected exactly 1 recorded mock for /widgets/racey despite %d concurrent requests, got %d", concurrency, raceyMocks)
	}
}

func TestHTTPServer_RecordMode_StripsAcceptEncodingFromUpstreamRequest(t *testing.T) {
	var gotAcceptEncoding string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/compressible" {
			gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	base, _ := startRecordingServer(t, upstream.URL, "", nil)

	req, _ := http.NewRequest(http.MethodGet, base+"/compressible", nil)
	req.Header.Set("Accept-Encoding", "gzip, br")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	resp.Body.Close() //nolint:errcheck

	// The caller's own "gzip, br" must not be forwarded verbatim: if it
	// were, Go's http.Transport would NOT auto-decompress the upstream's
	// response (it only does so when *it* sets Accept-Encoding), so any
	// gzip/br-compressed body would get captured as-is into the recorded
	// mock. Transport is still free to add its own "gzip" since we didn't
	// set one ourselves — that's what keeps auto-decompression working.
	if gotAcceptEncoding == "gzip, br" {
		t.Fatalf("expected the client's original Accept-Encoding not to be forwarded verbatim, got %q", gotAcceptEncoding)
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}

// TestHTTPServer_RecordMode_ScopedToOriginatingListener verifies that a mock
// captured via record mode on a named listener is stamped with that
// listener and is replayed locally (not re-proxied) on subsequent requests
// to the same listener, while staying invisible on the default listener.
func TestHTTPServer_RecordMode_ScopedToOriginatingListener(t *testing.T) {
	var upstreamHits int
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/widgets/1" {
			// Ignore incidental requests (e.g. the test helper's readiness
			// probe against "/") — only the path under test is counted.
			w.WriteHeader(http.StatusOK)
			return
		}
		mu.Lock()
		upstreamHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	defaultLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defaultPort := defaultLn.Addr().(*net.TCPAddr).Port
	_ = defaultLn.Close()

	namedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	namedPort := namedLn.Addr().(*net.TCPAddr).Port
	_ = namedLn.Close()

	cfg := &config.HTTPConfig{
		Enabled:   true,
		Port:      defaultPort,
		Listeners: []config.HTTPListener{{Name: "secure", Port: namedPort}},
		Record:    &config.HTTPRecordConfig{Enabled: true, Target: upstream.URL},
	}
	store := state.New()
	log := logger.New(100)
	srv := httpserver.New(cfg, store, scenarios.New(nil), log, nil)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck

	namedBase := fmt.Sprintf("http://127.0.0.1:%d", namedPort)
	defaultBase := fmt.Sprintf("http://127.0.0.1:%d", defaultPort)
	waitForHTTP(t, namedBase, 2*time.Second)
	waitForHTTP(t, defaultBase, 2*time.Second)

	// First request on the named listener: proxied and captured.
	resp1, err := http.Get(namedBase + "/widgets/1")
	if err != nil {
		t.Fatalf("GET named/widgets/1 (1st): %v", err)
	}
	_ = resp1.Body.Close()

	// Second identical request on the SAME named listener: must be
	// replayed locally (no new upstream hit) — this is the behavior that
	// was broken when captured mocks weren't stamped with their listener.
	resp2, err := http.Get(namedBase + "/widgets/1")
	if err != nil {
		t.Fatalf("GET named/widgets/1 (2nd): %v", err)
	}
	_ = resp2.Body.Close()

	mu.Lock()
	hits := upstreamHits
	mu.Unlock()
	if hits != 1 {
		t.Errorf("expected exactly 1 upstream hit (2nd request replayed locally), got %d", hits)
	}

	// The same path on the DEFAULT listener must still be a cache miss
	// (the recorded mock is scoped to "secure", not visible on default).
	resp3, err := http.Get(defaultBase + "/widgets/1")
	if err != nil {
		t.Fatalf("GET default/widgets/1: %v", err)
	}
	_ = resp3.Body.Close()

	mu.Lock()
	hits = upstreamHits
	mu.Unlock()
	if hits != 2 {
		t.Errorf("expected the default listener to miss and re-proxy (2 total upstream hits), got %d", hits)
	}

	mocks := srv.GetMocks()
	var namedCount, defaultCount int
	for _, m := range mocks {
		if m.Request.Path != "/widgets/1" {
			continue
		}
		switch m.Listener {
		case "secure":
			namedCount++
		case "":
			defaultCount++
		}
	}
	if namedCount != 1 {
		t.Errorf("expected exactly 1 mock scoped to the 'secure' listener, got %d", namedCount)
	}
	if defaultCount != 1 {
		t.Errorf("expected exactly 1 mock scoped to the default listener, got %d", defaultCount)
	}
}
