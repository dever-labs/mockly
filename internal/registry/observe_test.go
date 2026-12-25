package registry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

// syncBuffer is a bytes.Buffer safe to write from the server's goroutines
// while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// requestLines returns the JSON access-log entries written so far.
func (b *syncBuffer) requestLines(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(b.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if entry["msg"] == "request" {
			out = append(out, entry)
		}
	}
	return out
}

func TestHealthz(t *testing.T) {
	// Liveness needs no token, even on a private registry.
	s := newServer(t, func(c *registry.Config) { c.Private = true })
	resp, body := s.get("/healthz", "")
	if resp.StatusCode != http.StatusOK || string(body) != "ok\n" {
		t.Fatalf("GET /healthz: %s %q", resp.Status, body)
	}
	if resp, _ := s.get("/readyz", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /readyz: %s", resp.Status)
	}
}

// readyz fetches and decodes GET /readyz.
func readyz(t *testing.T, s *testServer) (int, registry.ReadyResponse) {
	t.Helper()
	resp, body := s.get("/readyz", "")
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("GET /readyz: Content-Type %q, body %q", ct, body)
	}
	var out registry.ReadyResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("GET /readyz: body %q: %v", body, err)
	}
	return resp.StatusCode, out
}

// gauge reads one of the server's gauges from /metrics.
func gauge(t *testing.T, s *testServer, name string) float64 {
	t.Helper()
	_, body := s.get("/metrics", "")
	v := metricValue(string(body), name)
	if v < 0 {
		t.Fatalf("no %s in /metrics", name)
	}
	return v
}

// TestReadyzMeansReadsWork is the regression test for a volume that can no
// longer be written (full, or remounted read-only) taking the registry's
// only replica out of service: /readyz answered 503 although every pack was
// still there to be fetched. Readiness is "can serve reads"; whether
// publishes are accepted is in the body and in the storage gauges.
func TestReadyzMeansReadsWork(t *testing.T) {
	skipIfRoot(t)
	defer registry.SetReadyCacheFor(0)()
	s := newServer(t, nil)
	s.publish("team/api:1.0.0", "v1")
	status, ready := readyz(t, s)
	if status != http.StatusOK || ready.Status != "ready" || !ready.Storage.Readable || !ready.Storage.Writable || !ready.Storage.AcceptingPublishes {
		t.Fatalf("GET /readyz on healthy storage: %d %+v", status, ready)
	}
	if runtime.GOOS == "linux" && (ready.Storage.FreeBytes == nil || *ready.Storage.FreeBytes == 0 || ready.Storage.TotalBytes == nil || *ready.Storage.TotalBytes < *ready.Storage.FreeBytes) {
		t.Fatalf("free/total bytes missing from /readyz: %+v", ready.Storage)
	}
	for name, want := range map[string]float64{
		"mockly_registry_storage_ready": 1, "mockly_registry_storage_readable": 1, "mockly_registry_storage_writable": 1,
	} {
		if got := gauge(t, s, name); got != want {
			t.Errorf("%s = %v on healthy storage, want %v", name, got, want)
		}
	}
	if runtime.GOOS == "linux" && gauge(t, s, "mockly_registry_storage_free_bytes") <= 0 {
		t.Error("mockly_registry_storage_free_bytes is not reported")
	}

	// The volume stops taking writes.
	if err := os.Chmod(s.storage, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(s.storage, 0o755) //nolint:errcheck
	status, ready = readyz(t, s)
	if status != http.StatusOK {
		t.Fatalf("GET /readyz with unwritable storage: %d, want 200 — reads still work, and a 503 here takes them down too", status)
	}
	if ready.Status != "degraded" || !ready.Storage.Readable || ready.Storage.Writable || ready.Storage.AcceptingPublishes {
		t.Fatalf("GET /readyz with unwritable storage: %+v, want degraded, readable, not writable", ready)
	}
	for name, want := range map[string]float64{
		"mockly_registry_storage_ready": 0, "mockly_registry_storage_readable": 1, "mockly_registry_storage_writable": 0,
	} {
		if got := gauge(t, s, name); got != want {
			t.Errorf("%s = %v with unwritable storage, want %v", name, got, want)
		}
	}
	// Reads do still work, and a publish is refused cleanly.
	if resp, _ := s.get("/v1/packs/team/api/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("a read with unwritable storage: %s", resp.Status)
	}
	if resp, _ := s.get("/v1/search?q=api", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("a search with unwritable storage: %s", resp.Status)
	}
	ref := s.ref("team/api:1.0.1")
	_, _, err := s.client(adminToken).Publish(context.Background(), ref, buildPack(t, ref, "v2", "d"))
	var se *pack.StatusError
	if !errors.As(err, &se) || se.Status != http.StatusServiceUnavailable || !strings.Contains(se.Detail, "not writable") {
		t.Fatalf("publish with unwritable storage: %v, want a 503 saying the storage is not writable", err)
	}
	// Liveness is unaffected: restarting the pod wouldn't fix the volume.
	if resp, _ := s.get("/healthz", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz with unwritable storage: %s", resp.Status)
	}

	// It recovers by itself.
	if err := os.Chmod(s.storage, 0o755); err != nil {
		t.Fatal(err)
	}
	if status, ready = readyz(t, s); status != http.StatusOK || ready.Status != "ready" {
		t.Fatalf("GET /readyz after the storage recovered: %d %+v", status, ready)
	}

	// Storage that can't even be read is the one thing that is not ready.
	if err := os.Chmod(s.storage, 0o000); err != nil {
		t.Fatal(err)
	}
	status, ready = readyz(t, s)
	if status != http.StatusServiceUnavailable || ready.Status != "unavailable" || ready.Storage.Readable {
		t.Fatalf("GET /readyz with unreadable storage: %d %+v, want 503 unavailable", status, ready)
	}
	if got := gauge(t, s, "mockly_registry_storage_readable"); got != 0 {
		t.Errorf("mockly_registry_storage_readable = %v with unreadable storage", got)
	}
}

// TestReadyzProbeIsCached: probes, scrapes and publishes share one look at
// the storage directory per second, so none of them can be turned into a
// stream of disk writes.
func TestReadyzProbeIsCached(t *testing.T) {
	defer registry.SetReadyCacheFor(time.Hour)()
	s := newServer(t, nil)
	s.get("/readyz", "")
	before := s.srv.StorageProbes()
	for range 25 {
		s.get("/readyz", "")
		s.get("/metrics", "")
	}
	if got := s.srv.StorageProbes() - before; got != 0 {
		t.Fatalf("50 probes and scrapes looked at the storage directory %d more times, want 0 within the cache period", got)
	}
}

// TestWriteProbeLeavesNothingBehind: the probe uses one fixed file name and
// removes it, and leftovers of the older random-named probes are cleared at
// startup.
func TestWriteProbeLeavesNothingBehind(t *testing.T) {
	defer registry.SetReadyCacheFor(0)()
	dir := t.TempDir()
	write(t, filepath.Join(dir, registry.WriteProbeName+"-1234567"), "")
	write(t, filepath.Join(dir, registry.WriteProbeName), "")
	s := newServer(t, func(c *registry.Config) { c.Storage = dir })
	probes := func() []string {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), registry.WriteProbeName) {
				out = append(out, e.Name())
			}
		}
		return out
	}
	if left := probes(); len(left) != 0 {
		t.Fatalf("probe files left after startup: %v", left)
	}
	for range 20 {
		s.get("/readyz", "")
	}
	if left := probes(); len(left) != 0 {
		t.Fatalf("probe files left after 20 probes: %v", left)
	}
	if got := s.srv.StorageProbes(); got < 20 {
		t.Fatalf("test premise: only %d probes ran", got)
	}
}

// waitFor polls cond for a few seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestAccessLog(t *testing.T) {
	var logs syncBuffer
	s := newServerLogging(t, func(c *registry.Config) { c.LogFormat = "json" }, &logs)
	s.publish("team/api:1.0.0", "v1")
	s.do(http.MethodGet, "/v1/packs/team/api/index.json", nil, map[string]string{"X-Forwarded-For": "203.0.113.9"})
	s.get("/v1/auth/whoami", "not-a-real-token")
	s.get("/healthz", "")
	s.get("/readyz", "")
	s.get("/nope", "")

	entries := logs.requestLines(t)
	find := func(method, path string) map[string]any {
		t.Helper()
		for _, e := range entries {
			if e["method"] == method && e["path"] == path {
				return e
			}
		}
		t.Fatalf("no access-log line for %s %s in:\n%s", method, path, logs.String())
		return nil
	}

	put := find(http.MethodPut, "/v1/packs/team/api/1.0.0")
	if put["status"] != float64(http.StatusCreated) || put["token"] != "admin" || put["level"] != "INFO" {
		t.Errorf("publish line = %v", put)
	}
	for _, field := range []string{"bytes", "duration_ms", "remote", "time"} {
		if _, ok := put[field]; !ok {
			t.Errorf("publish line has no %q field: %v", field, put)
		}
	}
	// One numeric field, in milliseconds, in both log formats (slog renders
	// a Duration as integer nanoseconds in JSON and as "5.49ms" in text).
	if ms, ok := put["duration_ms"].(float64); !ok || ms <= 0 || ms > 60_000 {
		t.Errorf("duration_ms = %v, want a number of milliseconds", put["duration_ms"])
	}
	if _, old := put["duration"]; old {
		t.Errorf("the access log still has a \"duration\" field: %v", put)
	}
	get := find(http.MethodGet, "/v1/packs/team/api/index.json")
	if _, hasToken := get["token"]; hasToken || get["status"] != float64(http.StatusOK) || get["bytes"].(float64) <= 0 {
		t.Errorf("anonymous read line = %v", get)
	}
	// Without trust_proxy, X-Forwarded-For is just something a client said.
	if get["remote"] != "127.0.0.1" {
		t.Errorf("remote = %v, want the peer address when trust_proxy is off", get["remote"])
	}
	if who := find(http.MethodGet, "/v1/auth/whoami"); who["status"] != float64(http.StatusUnauthorized) || who["token"] != nil {
		t.Errorf("rejected-token line = %v", who)
	}
	if nope := find(http.MethodGet, "/nope"); nope["status"] != float64(http.StatusNotFound) {
		t.Errorf("unmatched-route line = %v", nope)
	}
	// Probes are debug-level, so absent at the default level.
	for _, e := range entries {
		if e["path"] == "/healthz" || e["path"] == "/readyz" {
			t.Errorf("probe logged at the default level: %v", e)
		}
	}
	// No token ever reaches the log.
	for _, secret := range []string{adminToken, teamToken, readToken, "not-a-real-token"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log contains the token %q", secret)
		}
	}
}

func TestAccessLogTrustProxyAndDebugLevel(t *testing.T) {
	var logs syncBuffer
	s := newServerLogging(t, func(c *registry.Config) {
		c.LogFormat, c.LogLevel, c.TrustProxy = "json", "debug", true
	}, &logs)
	// The client claims 198.51.100.1; the proxy in front appended what it saw.
	s.do(http.MethodGet, "/v1/search", nil, map[string]string{"X-Forwarded-For": "198.51.100.1, 203.0.113.9"})
	s.get("/healthz", "")
	s.get("/v1/packs/a/b/index.json", "") // no X-Forwarded-For: falls back to the peer

	var sawSearch, sawProbe, sawFallback bool
	for _, e := range logs.requestLines(t) {
		switch e["path"] {
		case "/v1/search":
			sawSearch = true
			if e["remote"] != "203.0.113.9" {
				t.Errorf("remote = %v, want the last X-Forwarded-For entry", e["remote"])
			}
		case "/healthz":
			sawProbe = true
			if e["level"] != "DEBUG" {
				t.Errorf("probe level = %v, want DEBUG", e["level"])
			}
		case "/v1/packs/a/b/index.json":
			sawFallback = e["remote"] == "127.0.0.1"
		}
	}
	if !sawSearch || !sawProbe || !sawFallback {
		t.Fatalf("search=%v probe=%v fallback=%v in:\n%s", sawSearch, sawProbe, sawFallback, logs.String())
	}
}

// TestAccessLogTakesOnlyAnAddressFromXForwardedFor: with trust_proxy, what
// is not an IP address in X-Forwarded-For — a token pasted into the wrong
// header, text forging a log line — is not logged; the peer is. Nothing of
// the Authorization header is logged either, only the token's name.
func TestAccessLogTakesOnlyAnAddressFromXForwardedFor(t *testing.T) {
	var logs syncBuffer
	s := newServerLogging(t, func(c *registry.Config) {
		c.LogFormat, c.TrustProxy = "json", true
	}, &logs)
	const secret = "mkr-secret-in-the-wrong-header"
	s.do(http.MethodGet, "/v1/search", nil, map[string]string{"X-Forwarded-For": "Bearer " + secret, "Authorization": "Bearer " + adminToken})
	s.do(http.MethodGet, "/v1/packs/a/b/index.json", nil, map[string]string{"X-Forwarded-For": "[2001:db8::1]:443"})
	// An IPv6 zone is free text that parses as part of an address, bare or
	// with a port: the address is refused, and the peer is logged.
	const zoneSecret = "mkr-secret-in-a-zone"
	s.do(http.MethodGet, "/v1/search?zone=bare", nil, map[string]string{"X-Forwarded-For": "fe80::1%Bearer " + zoneSecret})
	s.do(http.MethodGet, "/v1/search?zone=port", nil, map[string]string{"X-Forwarded-For": "[fe80::1%" + zoneSecret + "]:443"})
	if strings.Contains(logs.String(), secret) || strings.Contains(logs.String(), adminToken) || strings.Contains(logs.String(), zoneSecret) {
		t.Fatalf("a header value reached the log:\n%s", logs.String())
	}
	seen := 0
	for _, e := range logs.requestLines(t) {
		switch e["path"] {
		case "/v1/search":
			seen++
			if e["remote"] != "127.0.0.1" {
				t.Errorf("remote = %v (query %v), want the peer for a non-address X-Forwarded-For", e["remote"], e["query"])
			}
		case "/v1/packs/a/b/index.json":
			seen++
			if e["remote"] != "2001:db8::1" {
				t.Errorf("remote = %v, want 2001:db8::1", e["remote"])
			}
		}
	}
	if seen != 4 {
		t.Fatalf("saw %d of 4 request lines:\n%s", seen, logs.String())
	}
}

func TestTextLogFormatIsTheDefault(t *testing.T) {
	var logs syncBuffer
	s := newServerLogging(t, nil, &logs)
	s.get("/v1/search", "")
	out := logs.String()
	if !strings.Contains(out, "msg=request") || !strings.Contains(out, "path=/v1/search") || strings.HasPrefix(out, "{") {
		t.Fatalf("default log output is not slog text:\n%s", out)
	}
	// The same numeric duration field as the JSON format.
	if !regexp.MustCompile(`\bduration_ms=[0-9]+(\.[0-9]+)?(\s|$)`).MatchString(out) {
		t.Fatalf("no numeric duration_ms field in the text log:\n%s", out)
	}
}

func TestMetrics(t *testing.T) {
	s := newServer(t, nil)
	s.publish("team/api:1.0.0", "v1")
	s.get("/v1/packs/team/api/index.json", "")
	s.get("/v1/packs/team/api/1.0.0/pack.tar.gz", "")
	s.get("/v1/packs/team/api/9.9.9/pack.tar.gz", "")
	s.get("/no/such/route", "")
	s.do("BREW", "/v1/search", nil, nil)
	s.do(http.MethodPut, "/v1/packs/team/api/1.0.1", strings.NewReader("x"), nil) // no token

	resp, body := s.get("/metrics", "")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("GET /metrics: %s (%s)", resp.Status, resp.Header.Get("Content-Type"))
	}
	out := string(body)
	for _, want := range []string{
		`mockly_registry_http_requests_total{method="PUT",route="/v1/packs/{namespace}/{name}/{tag}",status="201"} 1`,
		`mockly_registry_http_requests_total{method="GET",route="/v1/packs/{namespace}/{name}/index.json",status="200"} 1`,
		`mockly_registry_http_requests_total{method="GET",route="/v1/packs/{namespace}/{name}/{tag}/{file}",status="200"} 1`,
		`mockly_registry_http_requests_total{method="GET",route="/v1/packs/{namespace}/{name}/{tag}/{file}",status="404"} 1`,
		`mockly_registry_http_requests_total{method="GET",route="unmatched",status="404"} 1`,
		`mockly_registry_http_requests_total{method="other",route="unmatched",status="405"} 1`,
		`mockly_registry_http_request_duration_seconds_count{method="PUT",route="/v1/packs/{namespace}/{name}/{tag}",status="201"} 1`,
		`mockly_registry_publishes_total{result="created"} 1`,
		`mockly_registry_publishes_total{result="unauthorized"} 1`,
		`mockly_registry_uploads_in_flight 0`,
		`mockly_registry_storage_ready 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
	// A dedicated registry: none of the default one's process/Go collectors.
	if strings.Contains(out, "go_goroutines") || strings.Contains(out, "process_cpu") {
		t.Error("metrics include the default registry's collectors")
	}
	// Nothing a client sends becomes a label value.
	if strings.Contains(out, "BREW") || strings.Contains(out, "/no/such/route") || strings.Contains(out, "9.9.9") {
		t.Error("request-controlled text leaked into metric labels")
	}
}

func TestMetricsOnASeparateListener(t *testing.T) {
	s := newServer(t, func(c *registry.Config) { c.MetricsListen = "127.0.0.1:0" })
	resp, body := s.get("/metrics", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /metrics on the main listener with metrics_listen set: %s, want 404", resp.Status)
	}
	errorBody(t, resp, body)

	ms := httptest.NewServer(s.srv.MetricsHandler())
	defer ms.Close()
	mresp, err := http.Get(ms.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer mresp.Body.Close() //nolint:errcheck
	out, _ := io.ReadAll(mresp.Body)
	if mresp.StatusCode != http.StatusOK || !strings.Contains(string(out), "mockly_registry_http_requests_total") {
		t.Fatalf("metrics handler: %s\n%s", mresp.Status, out)
	}
}

func TestMirrorPullMetrics(t *testing.T) {
	up := newServer(t, nil)
	up.publish("team/api:1.0.0", "v1")
	mirror := mirrorOf(t, up.ts.URL, nil)
	mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", "")
	_, body := mirror.get("/metrics", "")
	if !strings.Contains(string(body), `mockly_registry_mirror_pulls_total{result="ok"} 1`) {
		t.Fatalf("mirror pull not counted:\n%s", grepLines(string(body), "mirror_pulls"))
	}
}

func grepLines(s, substr string) string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, substr) {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}
