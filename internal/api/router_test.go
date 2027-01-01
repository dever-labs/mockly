package api_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/dever-labs/mockly/internal/api"
	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// routerAPI is a management API started with cfg (its port set here) and,
// if ui is non-nil, that UI attached — as `mockly start` does.
type routerAPI struct {
	base string
	log  *logger.Logger
}

func startRouterAPI(t *testing.T, cfg *config.Config, ui http.FileSystem) routerAPI {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	cfg.Mockly.API.Port = ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	log := logger.New(100)
	srv := api.New(cfg, state.New(), scenarios.New(nil), log, nil,
		&stubHTTP{}, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	if ui != nil {
		srv.AttachUI(ui)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck

	base := fmt.Sprintf("http://127.0.0.1:%d", cfg.Mockly.API.Port)
	if cfg.Mockly.API.TLS == nil || !cfg.Mockly.API.TLS.Enabled {
		waitForHTTP(t, base+"/api/health", 2*time.Second)
	}
	return routerAPI{base: base, log: log}
}

// do sends a request with the given headers and returns the response, its
// body read.
func do(t *testing.T, method, url string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// wantJSONError checks resp is a JSON error of writeError's shape.
func wantJSONError(t *testing.T, what string, resp *http.Response, body string, status int) {
	t.Helper()
	if resp.StatusCode != status {
		t.Errorf("%s: status %d, want %d (body %q)", what, resp.StatusCode, status, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("%s: Content-Type %q, want application/json", what, ct)
	}
	var e map[string]string
	if err := json.Unmarshal([]byte(body), &e); err != nil || e["error"] == "" {
		t.Errorf("%s: body %q is not {\"error\": ...}", what, body)
	}
}

var testUI = fstest.MapFS{
	"index.html":       {Data: []byte("<!doctype html><title>mockly ui</title>")},
	"assets/app.js":    {Data: []byte("console.log('ui')")},
	"assets/style.css": {Data: []byte("body{}")},
}

// An unknown /api URL is a JSON 404 and a known one with another method a
// JSON 405, with or without the UI: never the UI's index.html.
func TestAPI_UnknownRoutes(t *testing.T) {
	for _, withUI := range []bool{false, true} {
		t.Run(fmt.Sprintf("ui=%v", withUI), func(t *testing.T) {
			var ui http.FileSystem
			if withUI {
				ui = http.FS(testUI)
			}
			a := startRouterAPI(t, &config.Config{}, ui)

			for _, path := range []string{"/api", "/api/", "/api/nope", "/api/mocks/htp", "/api/mocks/http/x/y"} {
				resp, body := do(t, "GET", a.base+path, nil)
				wantJSONError(t, "GET "+path, resp, body, http.StatusNotFound)
			}
			resp, body := do(t, "POST", a.base+"/api/nope", nil)
			wantJSONError(t, "POST /api/nope", resp, body, http.StatusNotFound)

			resp, body = do(t, "DELETE", a.base+"/api/health", nil)
			wantJSONError(t, "DELETE /api/health", resp, body, http.StatusMethodNotAllowed)
			if allow := resp.Header.Get("Allow"); allow != "GET, HEAD" {
				t.Errorf("DELETE /api/health: Allow %q, want \"GET, HEAD\"", allow)
			}
			resp, _ = do(t, "PATCH", a.base+"/api/logs", nil)
			if allow := resp.Header.Get("Allow"); allow != "GET, HEAD, DELETE" {
				t.Errorf("PATCH /api/logs: Allow %q, want \"GET, HEAD, DELETE\"", allow)
			}

			// The routes themselves are unaffected.
			if resp, body := do(t, "GET", a.base+"/api/health", nil); resp.StatusCode != 200 || !strings.Contains(body, "ok") {
				t.Errorf("GET /api/health: %d %q", resp.StatusCode, body)
			}
			if resp, _ := do(t, "GET", a.base+"/metrics", nil); resp.StatusCode != http.StatusNotFound {
				t.Errorf("GET /metrics (disabled): %d, want 404", resp.StatusCode)
			}

			resp, body = do(t, "GET", a.base+"/deep/link", nil)
			if withUI {
				if resp.StatusCode != 200 || !strings.Contains(body, "mockly ui") {
					t.Errorf("GET /deep/link with UI: %d %q, want index.html", resp.StatusCode, body)
				}
			} else if resp.StatusCode != http.StatusNotFound || strings.Contains(resp.Header.Get("Content-Type"), "json") {
				t.Errorf("GET /deep/link without UI: %d %s, want a plain 404", resp.StatusCode, resp.Header.Get("Content-Type"))
			}
		})
	}
}

func TestAPI_UIServing(t *testing.T) {
	a := startRouterAPI(t, &config.Config{}, http.FS(testUI))

	for _, path := range []string{"/", "/deep/link", "/scenarios/abc", "/assets/", "/assets/missing.js", "/index.html"} {
		resp, body := do(t, "GET", a.base+path, nil)
		if resp.StatusCode != 200 || !strings.Contains(body, "mockly ui") {
			t.Errorf("GET %s: %d %q, want index.html", path, resp.StatusCode, body)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("GET %s: Content-Type %q, want text/html", path, ct)
		}
	}
	for path, want := range map[string]struct{ ct, body string }{
		"/assets/app.js":    {"text/javascript", "console.log('ui')"},
		"/assets/style.css": {"text/css", "body{}"},
	} {
		resp, body := do(t, "GET", a.base+path, nil)
		if resp.StatusCode != 200 || body != want.body {
			t.Errorf("GET %s: %d %q, want %q", path, resp.StatusCode, body, want.body)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, want.ct) {
			t.Errorf("GET %s: Content-Type %q, want %s", path, ct, want.ct)
		}
	}
	resp, body := do(t, "GET", a.base+"/api/nope", nil)
	wantJSONError(t, "GET /api/nope", resp, body, http.StatusNotFound)
}

func TestAPI_CORS(t *testing.T) {
	preflight := func(origin, method, headers string) map[string]string {
		h := map[string]string{"Origin": origin, "Access-Control-Request-Method": method}
		if headers != "" {
			h["Access-Control-Request-Headers"] = headers
		}
		return h
	}

	t.Run("default", func(t *testing.T) {
		a := startRouterAPI(t, &config.Config{}, nil)
		resp, _ := do(t, "OPTIONS", a.base+"/api/mocks/http", preflight("http://any.example", "DELETE", "X-Anything"))
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
			t.Errorf("preflight: Allow-Origin %q, want *", got)
		}
		if got := resp.Header.Get("Access-Control-Allow-Methods"); got != "DELETE" {
			t.Errorf("preflight: Allow-Methods %q, want DELETE", got)
		}
		resp, _ = do(t, "GET", a.base+"/api/health", map[string]string{"Origin": "http://any.example"})
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
			t.Errorf("GET: Allow-Origin %q, want *", got)
		}
	})

	t.Run("custom", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Mockly.API.CORS = &config.CORSConfig{
			AllowedOrigins: []string{"http://ok.example"},
			AllowedMethods: []string{"GET", "POST"},
			AllowedHeaders: []string{"X-Custom"},
		}
		a := startRouterAPI(t, cfg, nil)

		resp, _ := do(t, "OPTIONS", a.base+"/api/mocks/http", preflight("http://ok.example", "POST", "X-Custom"))
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "http://ok.example" {
			t.Errorf("allowed preflight: Allow-Origin %q, want http://ok.example", got)
		}
		if got := resp.Header.Get("Access-Control-Allow-Methods"); got != "POST" {
			t.Errorf("allowed preflight: Allow-Methods %q, want POST", got)
		}
		if got := resp.Header.Get("Access-Control-Allow-Headers"); !strings.EqualFold(got, "X-Custom") {
			t.Errorf("allowed preflight: Allow-Headers %q, want X-Custom", got)
		}
		for name, h := range map[string]map[string]string{
			"origin": preflight("http://evil.example", "POST", ""),
			"method": preflight("http://ok.example", "DELETE", ""),
			"header": preflight("http://ok.example", "POST", "X-Other"),
		} {
			resp, _ := do(t, "OPTIONS", a.base+"/api/mocks/http", h)
			if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
				t.Errorf("preflight with disallowed %s: Allow-Origin %q, want none", name, got)
			}
		}

		resp, _ = do(t, "GET", a.base+"/api/health", map[string]string{"Origin": "http://ok.example"})
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "http://ok.example" {
			t.Errorf("GET from allowed origin: Allow-Origin %q", got)
		}
		resp, _ = do(t, "GET", a.base+"/api/health", map[string]string{"Origin": "http://evil.example"})
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("GET from disallowed origin: Allow-Origin %q, want none", got)
		}
	})

	t.Run("disabled", func(t *testing.T) {
		cfg := &config.Config{}
		off := false
		cfg.Mockly.API.CORS = &config.CORSConfig{Enabled: &off}
		a := startRouterAPI(t, cfg, nil)
		resp, _ := do(t, "OPTIONS", a.base+"/api/mocks/http", preflight("http://any.example", "GET", ""))
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("preflight: Allow-Origin %q, want none", got)
		}
		resp, _ = do(t, "GET", a.base+"/api/health", map[string]string{"Origin": "http://any.example"})
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("GET: Allow-Origin %q, want none", got)
		}
	})
}

// waitUntil polls cond until it holds or 5s pass.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// openLogStream opens GET /api/logs/stream; cancel ends the request.
func openLogStream(t *testing.T, base, origin string) (*http.Response, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", base+"/api/logs/stream", nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	// The headers must come before any entry is logged: do not wait for
	// them forever.
	client := &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 5 * time.Second}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/logs/stream: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, cancel
}

func TestAPI_LogStream(t *testing.T) {
	cfg := &config.Config{}
	cfg.Mockly.API.CORS = &config.CORSConfig{AllowedOrigins: []string{"http://ok.example"}}
	a := startRouterAPI(t, cfg, nil)

	// The headers arrive before any entry is logged.
	resp, cancel := openLogStream(t, a.base, "http://ok.example")
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type %q, want text/event-stream", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("Cache-Control %q, want no-cache", cc)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "http://ok.example" {
		t.Errorf("Allow-Origin %q, want the allowed origin", got)
	}
	waitUntil(t, "the stream's subscription", func() bool { return a.log.SubscriberCount() == 1 })

	a.log.Log(logger.Entry{ID: "e1", Protocol: "http", Method: "GET", Path: "/streamed", Status: 201})
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil {
		t.Fatalf("reading the stream: %v", err)
	}
	data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
	if !ok {
		t.Fatalf("frame %q is not a data: frame", line)
	}
	var e logger.Entry
	if err := json.Unmarshal([]byte(data), &e); err != nil || e.ID != "e1" || e.Path != "/streamed" || e.Status != 201 {
		t.Errorf("frame data %q (err %v), want the logged entry", data, err)
	}

	// The client going away ends the handler and its subscription.
	cancel()
	waitUntil(t, "the handler to unsubscribe", func() bool { return a.log.SubscriberCount() == 0 })

	// A disallowed origin gets no CORS header: the configured
	// allowed_origins apply to the stream too.
	resp, _ = openLogStream(t, a.base, "http://evil.example")
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("disallowed origin: Allow-Origin %q, want none", got)
	}
}

// writeTestCert writes a self-signed certificate for 127.0.0.1 and its key,
// and returns their paths and a pool trusting it.
func writeTestCert(t *testing.T) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "mockly-api-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "api.crt"), filepath.Join(dir, "api.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certFile, keyFile, pool
}

// getTLS polls GET url over TLS until the server answers.
func getTLS(t *testing.T, client *http.Client, url string) (*http.Response, string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get(url)
		if err == nil {
			defer resp.Body.Close() //nolint:errcheck
			b, _ := io.ReadAll(resp.Body)
			return resp, string(b)
		}
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) || time.Now().After(deadline) {
			t.Fatalf("GET %s: %v", url, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAPI_TLS(t *testing.T) {
	t.Run("cert_file", func(t *testing.T) {
		certFile, keyFile, pool := writeTestCert(t)
		cfg := &config.Config{}
		cfg.Mockly.API.TLS = &config.TLSConfig{Enabled: true, CertFile: certFile, KeyFile: keyFile}
		a := startRouterAPI(t, cfg, nil)
		httpsBase := strings.Replace(a.base, "http://", "https://", 1)

		// Verified against the configured certificate.
		client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
		resp, body := getTLS(t, client, httpsBase+"/api/health")
		if resp.StatusCode != 200 || !strings.Contains(body, "ok") {
			t.Errorf("GET /api/health over TLS: %d %q", resp.StatusCode, body)
		}
		if resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 || resp.TLS.PeerCertificates[0].Subject.CommonName != "mockly-api-test" {
			t.Error("the API did not serve the configured certificate")
		}

		// Plain HTTP is not served.
		if resp, err := http.Get(a.base + "/api/health"); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				t.Error("plain HTTP GET /api/health succeeded on a TLS-only API")
			}
		}
	})

	t.Run("self_signed", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.Mockly.API.TLS = &config.TLSConfig{Enabled: true}
		a := startRouterAPI(t, cfg, nil)
		httpsBase := strings.Replace(a.base, "http://", "https://", 1)

		client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}}} //nolint:gosec // generated self-signed cert
		resp, body := getTLS(t, client, httpsBase+"/api/health")
		if resp.StatusCode != 200 || !strings.Contains(body, "ok") {
			t.Errorf("GET /api/health over TLS: %d %q", resp.StatusCode, body)
		}
		if resp.TLS == nil {
			t.Error("response not over TLS")
		}
	})
}

// HEAD is answered by the GET route, without a body: a monitor's
// HEAD /api/health, and the UI's pages.
func TestAPI_Head(t *testing.T) {
	a := startRouterAPI(t, &config.Config{}, http.FS(testUI))
	for _, path := range []string{"/api/health", "/api/mocks/http", "/", "/deep/link", "/assets/app.js", "/api/logs/stream"} {
		resp, body := do(t, "HEAD", a.base+path, nil)
		if resp.StatusCode != 200 {
			t.Errorf("HEAD %s: %d, want 200", path, resp.StatusCode)
		}
		if body != "" {
			t.Errorf("HEAD %s: body %q, want none", path, body)
		}
	}
	if resp, _ := do(t, "HEAD", a.base+"/api/health", nil); resp.Header.Get("Content-Type") != "application/json" {
		t.Errorf("HEAD /api/health: Content-Type %q, want GET's", resp.Header.Get("Content-Type"))
	}
	if resp, _ := do(t, "HEAD", a.base+"/api/nope", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("HEAD /api/nope: %d, want 404", resp.StatusCode)
	}
	waitUntil(t, "no log stream subscribers", func() bool { return a.log.SubscriberCount() == 0 })
}
