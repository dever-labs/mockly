package registry_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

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

func TestReadyzReflectsStorageWritability(t *testing.T) {
	skipIfRoot(t)
	s := newServer(t, nil)
	if resp, body := s.get("/readyz", ""); resp.StatusCode != http.StatusOK || string(body) != "ok\n" {
		t.Fatalf("GET /readyz: %s %q", resp.Status, body)
	}

	if err := os.Chmod(s.storage, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(s.storage, 0o755) //nolint:errcheck
	// The probe result is cached briefly; the registry must go unready once
	// it expires.
	waitFor(t, "readyz to report unwritable storage", func() bool {
		resp, body := s.get("/readyz", "")
		if resp.StatusCode != http.StatusServiceUnavailable {
			return false
		}
		if msg := errorBody(t, resp, body); !strings.Contains(msg, "not writable") {
			t.Fatalf("readyz error = %q", msg)
		}
		return true
	})
	if _, body := s.get("/metrics", ""); !strings.Contains(string(body), "mockly_registry_storage_ready 0") {
		t.Errorf("storage_ready gauge is not 0 while storage is unwritable")
	}
	// Liveness is unaffected: restarting the pod wouldn't fix the volume.
	if resp, _ := s.get("/healthz", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz with unwritable storage: %s", resp.Status)
	}

	if err := os.Chmod(s.storage, 0o755); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "readyz to recover", func() bool {
		resp, _ := s.get("/readyz", "")
		return resp.StatusCode == http.StatusOK
	})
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
	for _, field := range []string{"bytes", "duration", "remote", "time"} {
		if _, ok := put[field]; !ok {
			t.Errorf("publish line has no %q field: %v", field, put)
		}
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

func TestTextLogFormatIsTheDefault(t *testing.T) {
	var logs syncBuffer
	s := newServerLogging(t, nil, &logs)
	s.get("/v1/search", "")
	if out := logs.String(); !strings.Contains(out, "msg=request") || !strings.Contains(out, "path=/v1/search") || strings.HasPrefix(out, "{") {
		t.Fatalf("default log output is not slog text:\n%s", out)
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
