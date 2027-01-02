package httpserver_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/httpserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
	"github.com/dever-labs/mockly/internal/streamregistry"
	"github.com/dever-labs/mockly/internal/testutil"
)

// startTestServer starts an HTTP mock server on a free port and returns its base URL.
// The server is stopped automatically when the test ends.
func startTestServer(t *testing.T, mocks []config.HTTPMock, sc *scenarios.Store) string {
	t.Helper()
	base, _ := startTestServerWithHandle(t, mocks, sc)
	return base
}

// startTestServerWithHandle is like startTestServer but also returns the
// *httpserver.Server itself, for tests that need to call its stream
// management methods (ListStreams/PushStream/CloseStream).
func startTestServerWithHandle(t *testing.T, mocks []config.HTTPMock, sc *scenarios.Store) (string, *httpserver.Server) {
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
		Mocks:   mocks,
	}
	if sc == nil {
		sc = scenarios.New(nil)
	}
	store := state.New()
	log := logger.New(100)
	srv := httpserver.New(cfg, store, sc, log, nil)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForHTTP(t, base, 2*time.Second)
	return base, srv
}

func TestHTTPServer_BasicGET(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "get-users",
		Request:  config.HTTPRequest{Method: "GET", Path: "/api/users"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`[{"id":1}]`), Headers: map[string]string{"Content-Type": "application/json"}},
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/api/users")
	if err != nil {
		t.Fatalf("GET error: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != 200 {
		t.Errorf("want 200, got %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}
	if string(body) != `[{"id":1}]` {
		t.Errorf("unexpected body: %q", body)
	}
}

func TestHTTPServer_NoMatchReturns404(t *testing.T) {
	base := startTestServer(t, nil, nil)

	resp, err := http.Get(base + "/nonexistent")
	if err != nil {
		t.Fatalf("GET error: %v", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != 404 {
		t.Errorf("want 404, got %d", resp.StatusCode)
	}
}

func TestHTTPServer_WildcardPath(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "m",
		Request:  config.HTTPRequest{Method: "GET", Path: "/api/*"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("ok")},
	}}
	base := startTestServer(t, mocks, nil)

	for _, path := range []string{"/api/users", "/api/users/123", "/api/orders"} {
		resp, _ := http.Get(base + path)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("path %s: want 200, got %d", path, resp.StatusCode)
		}
	}
}

func TestHTTPServer_MidSegmentWildcardPath(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "regions",
		Request:  config.HTTPRequest{Method: "GET", Path: "/transactional-email/v1alpha1/regions/*/emails"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"emails":[]}`)},
	}}
	base := startTestServer(t, mocks, nil)

	// Wildcard segment matches any single region name.
	for _, region := range []string{"fr-par", "nl-ams", "pl-waw"} {
		path := "/transactional-email/v1alpha1/regions/" + region + "/emails"
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("path %s: want 200, got %d", path, resp.StatusCode)
		}
	}

	// Extra segment should not match.
	resp, _ := http.Get(base + "/transactional-email/v1alpha1/regions/fr-par/extra/emails")
	_ = resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("extra segment: want 404, got %d", resp.StatusCode)
	}
}

func TestHTTPServer_NamedWildcard_LogsPathParams(t *testing.T) {
	log := logger.New(100)
	mocks := []config.HTTPMock{{
		ID:       "regions",
		Request:  config.HTTPRequest{Method: "GET", Path: "/regions/{region}/emails"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"emails":[]}`)},
	}}

	cfg := &config.HTTPConfig{Enabled: true}
	store := state.New()
	sc := scenarios.New(nil)
	srv := httpserver.New(cfg, store, sc, log, nil)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	cfg.Port = port
	srv.SetMocks(mocks)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForHTTP(t, base, 2*time.Second)

	resp, err := http.Get(base + "/regions/fr-par/emails")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}

	entries := log.Entries()
	if len(entries) == 0 {
		t.Fatal("expected log entry")
	}
	params := entries[len(entries)-1].PathParams
	if params["region"] != "fr-par" {
		t.Errorf("expected PathParams[region]=fr-par, got %q", params["region"])
	}
}

func TestHTTPServer_POST_WithBody(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "create",
		Request:  config.HTTPRequest{Method: "POST", Path: "/users"},
		Response: config.HTTPResponse{Status: 201, Body: config.NewHTTPBodyLiteral(`{"id":99}`), Headers: map[string]string{"Content-Type": "application/json"}},
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Post(base+"/users", "application/json", strings.NewReader(`{"name":"Bob"}`))
	if err != nil {
		t.Fatalf("POST error: %v", err)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != 201 {
		t.Errorf("want 201, got %d", resp.StatusCode)
	}
}

func TestHTTPServer_ScenarioPatch_OverridesStatus(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "token",
		Request:  config.HTTPRequest{Method: "POST", Path: "/token"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"access_token":"abc"}`)},
	}}
	sc := scenarios.New([]config.Scenario{{
		ID: "auth-down",
		Patches: []config.MockPatch{
			{MockID: "token", Status: 503, Body: `{"error":"down"}`},
		},
	}})
	base := startTestServer(t, mocks, sc)

	// Without scenario: 200
	r1, err := http.Post(base+"/token", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /token: %v", err)
	}
	_ = r1.Body.Close()
	if r1.StatusCode != 200 {
		t.Errorf("before activation: want 200, got %d", r1.StatusCode)
	}

	// Activate scenario
	sc.Activate("auth-down")

	// With scenario: 503
	r2, err := http.Post(base+"/token", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /token (after activate): %v", err)
	}
	defer r2.Body.Close() //nolint:errcheck
	if r2.StatusCode != 503 {
		t.Errorf("after activation: want 503, got %d", r2.StatusCode)
	}
	body, err := io.ReadAll(r2.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}
	if !strings.Contains(string(body), "down") {
		t.Errorf("expected 'down' in body, got %q", body)
	}
}

func TestHTTPServer_ScenarioPatch_Disabled(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "resource",
		Request:  config.HTTPRequest{Method: "GET", Path: "/resource"},
		Response: config.HTTPResponse{Status: 200},
	}}
	sc := scenarios.New([]config.Scenario{{
		ID:      "hide",
		Patches: []config.MockPatch{{MockID: "resource", Disabled: true}},
	}})
	base := startTestServer(t, mocks, sc)

	sc.Activate("hide")
	resp, _ := http.Get(base + "/resource")
	_ = resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("disabled mock should return 404, got %d", resp.StatusCode)
	}
}

func TestHTTPServer_ScenarioPatch_EscapesHTMLBody(t *testing.T) {
	// A scenario patch's Body was rendered with the plain (non-escaping)
	// engine.Render regardless of the response's actual Content-Type, unlike
	// every other body-producing path in this file (which use
	// engine.RenderHTTPBody / IsHTMLContentType to pick the HTML-escaping
	// renderer for text/html responses). That let request-derived templated
	// data reflected via a patch reopen the exact reflected-XSS hole this
	// server's Content-Type/nosniff hardening was meant to close.
	mocks := []config.HTTPMock{{
		ID:      "page",
		Request: config.HTTPRequest{Method: "GET", Path: "/page"},
		Response: config.HTTPResponse{
			Status:  200,
			Body:    config.NewHTTPBodyLiteral(`<p>hi</p>`),
			Headers: map[string]string{"Content-Type": "text/html"},
		},
	}}
	sc := scenarios.New([]config.Scenario{{
		ID: "greet",
		Patches: []config.MockPatch{
			{MockID: "page", Body: `<p>{{.request.query.name}}</p>`},
		},
	}})
	base := startTestServer(t, mocks, sc)
	sc.Activate("greet")

	resp, err := http.Get(base + `/page?name=` + url.QueryEscape(`<script>alert(1)</script>`))
	if err != nil {
		t.Fatalf("GET /page: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}
	got := string(body)
	if strings.Contains(got, "<script>") {
		t.Errorf("scenario patch body must HTML-escape templated data in a text/html response, got: %q", got)
	}
	if !strings.Contains(got, "&lt;script&gt;") {
		t.Errorf("want HTML-escaped script tag in patched body, got: %q", got)
	}
}

func TestHTTPServer_GlobalFault_StatusOverride(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "ok",
		Request:  config.HTTPRequest{Method: "GET", Path: "/ok"},
		Response: config.HTTPResponse{Status: 200},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{Status: 503, ErrorRate: 0}})

	resp, _ := http.Get(base + "/ok")
	_ = resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Errorf("global fault should override to 503, got %d", resp.StatusCode)
	}

	sc.ClearDirectFaults()
	resp2, _ := http.Get(base + "/ok")
	_ = resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Errorf("after clear fault: want 200, got %d", resp2.StatusCode)
	}
}

func TestHTTPServer_GlobalFault_Delay(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "fast",
		Request:  config.HTTPRequest{Method: "GET", Path: "/fast"},
		Response: config.HTTPResponse{Status: 200},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	// No fault: should be fast.
	t0 := time.Now()
	http.Get(base + "/fast") //nolint:errcheck
	baseline := time.Since(t0)

	// Add 100ms fault delay.
	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{Delay: config.Duration{Duration: 100 * time.Millisecond}}})
	t1 := time.Now()
	http.Get(base + "/fast") //nolint:errcheck
	withFault := time.Since(t1)
	sc.ClearDirectFaults()

	if withFault < 80*time.Millisecond {
		t.Errorf("expected ≥80ms with fault, got %v (baseline %v)", withFault, baseline)
	}
}

func TestHTTPServer_TemplateResponse(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "time",
		Request:  config.HTTPRequest{Method: "GET", Path: "/time"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"time":"{{now}}"}`)},
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/time")
	if err != nil {
		t.Fatalf("GET /time: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}

	var m map[string]string
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("response not valid JSON: %v — body: %s", err, body)
	}
	if m["time"] == "{{now}}" {
		t.Error("template was not rendered")
	}
	if m["time"] == "" {
		t.Error("time value should not be empty")
	}
}

func TestHTTPServer_PathRegex_Field(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "user-by-id",
		Request:  config.HTTPRequest{Method: "GET", PathRegex: `^/users/\d+$`},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("ok")},
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/users/42")
	if err != nil {
		t.Fatalf("GET /users/42: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("want 200 for regex match, got %d", resp.StatusCode)
	}

	resp2, err := http.Get(base + "/users/alice")
	if err != nil {
		t.Fatalf("GET /users/alice: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != 404 {
		t.Fatalf("want 404 for regex miss, got %d", resp2.StatusCode)
	}
}

func TestHTTPServer_NamedParam_TemplateInBody(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "user-by-id",
		Request: config.HTTPRequest{Method: "GET", Path: "/users/{id}"},
		Response: config.HTTPResponse{
			Status: 200,
			Body:   config.NewHTTPBodyLiteral(`{"user":"{{.request.params.id}}"}`),
			Headers: map[string]string{
				"Content-Type": "application/json",
			},
		},
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/users/42")
	if err != nil {
		t.Fatalf("GET /users/42: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != 200 {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}
	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got["user"] != "42" {
		t.Errorf("want user=42, got %q", got["user"])
	}
}

func TestHTTPServer_RequestQuery_TemplateInBody(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "search",
		Request:  config.HTTPRequest{Method: "GET", Path: "/search"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{{.request.query.filter}}`)},
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/search?filter=active")
	if err != nil {
		t.Fatalf("GET /search?filter=active: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}
	if string(body) != "active" {
		t.Errorf("want active, got %q", body)
	}
}

func TestHTTPServer_RequestHeader_TemplateInBody(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "trace",
		Request:  config.HTTPRequest{Method: "GET", Path: "/trace"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{{index .request.headers "X-Trace"}}`)},
	}}
	base := startTestServer(t, mocks, nil)

	req, err := http.NewRequest(http.MethodGet, base+"/trace", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-Trace", "trace-123")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /trace: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}
	if string(body) != "trace-123" {
		t.Errorf("want trace-123, got %q", body)
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func waitForHTTP(t *testing.T, base string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/")
		if err == nil {
			_ = resp.Body.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("server at %s did not start within %v", base, timeout)
}

// startTestServerWithServer is like startTestServer but also returns the server
// so tests can inspect call counts etc.
func startTestServerWithServer(t *testing.T, mocks []config.HTTPMock, sc *scenarios.Store) (string, *httpserver.Server) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	cfg := &config.HTTPConfig{Enabled: true, Port: port, Mocks: mocks}
	if sc == nil {
		sc = scenarios.New(nil)
	}
	store := state.New()
	log := logger.New(100)
	srv := httpserver.New(cfg, store, sc, log, nil)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForHTTP(t, base, 2*time.Second)
	return base, srv
}

func TestHTTPServer_QueryParams(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID:       "admin",
			Request:  config.HTTPRequest{Method: "GET", Path: "/users", Query: map[string]string{"role": "admin"}},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"role":"admin"}`)},
		},
		{
			ID:       "fallback",
			Request:  config.HTTPRequest{Method: "GET", Path: "/users"},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"role":"other"}`)},
		},
	}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/users?role=admin")
	if err != nil {
		t.Fatalf("GET /users?role=admin: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}
	if !strings.Contains(string(body), `"admin"`) {
		t.Errorf("expected admin response, got %q", body)
	}

	resp2, err := http.Get(base + "/users?role=user")
	if err != nil {
		t.Fatalf("GET /users?role=user: %v", err)
	}
	defer resp2.Body.Close() //nolint:errcheck
	body2, err := io.ReadAll(resp2.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}
	if !strings.Contains(string(body2), `"other"`) {
		t.Errorf("expected fallback response, got %q", body2)
	}
}

func TestHTTPServer_NearMissDiagnostics(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID:       "create-user",
			Request:  config.HTTPRequest{Method: "POST", Path: "/users"},
			Response: config.HTTPResponse{Status: 201},
		},
	}
	base := startTestServer(t, mocks, nil)

	// Default (non-debug) 404: unchanged flat body, no near-miss info leaked.
	resp, err := http.Get(base + "/users")
	if err != nil {
		t.Fatalf("GET /users: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "near_miss") {
		t.Errorf("expected no near-miss info in default 404 body, got %q", body)
	}

	// "?debug=true": near-miss diagnostics included in the 404 body.
	resp2, err := http.Get(base + "/users?debug=true")
	if err != nil {
		t.Fatalf("GET /users?debug=true: %v", err)
	}
	defer resp2.Body.Close() //nolint:errcheck
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", resp2.StatusCode)
	}
	body2, _ := io.ReadAll(resp2.Body)
	var payload struct {
		Error      string `json:"error"`
		NearMisses []struct {
			MockID string `json:"mock_id"`
			Reason string `json:"reason"`
		} `json:"near_misses"`
	}
	if err := json.Unmarshal(body2, &payload); err != nil {
		t.Fatalf("failed to parse debug 404 body %q: %v", body2, err)
	}
	if len(payload.NearMisses) != 1 || payload.NearMisses[0].MockID != "create-user" {
		t.Fatalf("expected one near-miss for create-user, got %+v", payload.NearMisses)
	}
	if !strings.Contains(payload.NearMisses[0].Reason, "method mismatch") {
		t.Errorf("expected a method-mismatch reason, got %q", payload.NearMisses[0].Reason)
	}

	// "X-Mockly-Debug: true" header achieves the same thing.
	req, _ := http.NewRequest(http.MethodGet, base+"/users", nil)
	req.Header.Set("X-Mockly-Debug", "true")
	resp3, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /users with debug header: %v", err)
	}
	defer resp3.Body.Close() //nolint:errcheck
	body3, _ := io.ReadAll(resp3.Body)
	if !strings.Contains(string(body3), "create-user") {
		t.Errorf("expected near-miss info via debug header, got %q", body3)
	}
}

func TestHTTPServer_QueryParams_RegexAbsenceAndRepeated(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID: "order",
			Request: config.HTTPRequest{
				Method: "GET",
				Path:   "/orders",
				Query:  map[string]string{"order_id": `re:^ORD-\d+$`, "debug": "!present"},
			},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"matched":true}`)},
		},
		{
			ID:       "tagged",
			Request:  config.HTTPRequest{Method: "GET", Path: "/items", Query: map[string]string{"tag": "b"}},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"tagged":true}`)},
		},
	}
	base := startTestServer(t, mocks, nil)

	// order_id regex matches, debug absent → matched.
	resp, err := http.Get(base + "/orders?order_id=ORD-42")
	if err != nil {
		t.Fatalf("GET /orders?order_id=ORD-42: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200 for matching order_id, got %d", resp.StatusCode)
	}

	// order_id doesn't match the regex → no match (404).
	resp2, err := http.Get(base + "/orders?order_id=not-an-order")
	if err != nil {
		t.Fatalf("GET /orders?order_id=not-an-order: %v", err)
	}
	defer resp2.Body.Close() //nolint:errcheck
	if resp2.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404 for non-conforming order_id, got %d", resp2.StatusCode)
	}

	// debug present → disallowed, no match.
	resp3, err := http.Get(base + "/orders?order_id=ORD-42&debug=1")
	if err != nil {
		t.Fatalf("GET /orders?order_id=ORD-42&debug=1: %v", err)
	}
	defer resp3.Body.Close() //nolint:errcheck
	if resp3.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404 when disallowed debug param is present, got %d", resp3.StatusCode)
	}

	// Repeated tag param: match succeeds if any occurrence satisfies the value.
	resp4, err := http.Get(base + "/items?tag=a&tag=b&tag=c")
	if err != nil {
		t.Fatalf("GET /items?tag=a&tag=b&tag=c: %v", err)
	}
	defer resp4.Body.Close() //nolint:errcheck
	if resp4.StatusCode != http.StatusOK {
		t.Errorf("expected 200 when a repeated tag value matches, got %d", resp4.StatusCode)
	}

	resp5, err := http.Get(base + "/items?tag=a&tag=c")
	if err != nil {
		t.Fatalf("GET /items?tag=a&tag=c: %v", err)
	}
	defer resp5.Body.Close() //nolint:errcheck
	if resp5.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404 when no repeated tag value matches, got %d", resp5.StatusCode)
	}
}

func TestHTTPServer_BodyJSON(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID:       "gbp",
			Request:  config.HTTPRequest{Method: "POST", Path: "/pay", BodyJSON: map[string]string{"currency": "GBP"}},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"ok":true}`)},
		},
		{
			ID:       "other",
			Request:  config.HTTPRequest{Method: "POST", Path: "/pay"},
			Response: config.HTTPResponse{Status: 422, Body: config.NewHTTPBodyLiteral(`{"ok":false}`)},
		},
	}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Post(base+"/pay", "application/json", strings.NewReader(`{"currency":"GBP","amount":100}`))
	if err != nil {
		t.Fatalf("POST /pay GBP: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != 200 {
		t.Errorf("expected 200 for GBP, got %d", resp.StatusCode)
	}

	resp2, err := http.Post(base+"/pay", "application/json", strings.NewReader(`{"currency":"USD","amount":100}`))
	if err != nil {
		t.Fatalf("POST /pay USD: %v", err)
	}
	defer resp2.Body.Close() //nolint:errcheck
	if resp2.StatusCode != 422 {
		t.Errorf("expected 422 for USD, got %d", resp2.StatusCode)
	}
}

func TestHTTPServer_Sequence_HoldLast(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "flaky",
		Request:  config.HTTPRequest{Method: "GET", Path: "/data"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"ok":true}`)},
		Sequence: []config.HTTPResponse{
			{Status: 503, Body: config.NewHTTPBodyLiteral(`{"error":"down"}`)},
			{Status: 503, Body: config.NewHTTPBodyLiteral(`{"error":"down"}`)},
			{Status: 200, Body: config.NewHTTPBodyLiteral(`{"ok":true}`)},
		},
		SequenceExhausted: "hold_last",
	}}
	base := startTestServer(t, mocks, nil)

	codes := []int{503, 503, 200, 200, 200}
	for i, want := range codes {
		resp, _ := http.Get(base + "/data")
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("call %d: want %d, got %d", i+1, want, resp.StatusCode)
		}
	}
}

func TestHTTPServer_Sequence_Loop(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "cycler",
		Request:  config.HTTPRequest{Method: "GET", Path: "/cycle"},
		Response: config.HTTPResponse{Status: 200},
		Sequence: []config.HTTPResponse{
			{Status: 200, Body: config.NewHTTPBodyLiteral(`"a"`)},
			{Status: 200, Body: config.NewHTTPBodyLiteral(`"b"`)},
		},
		SequenceExhausted: "loop",
	}}
	base := startTestServer(t, mocks, nil)

	expected := []string{`"a"`, `"b"`, `"a"`, `"b"`}
	for i, want := range expected {
		resp, _ := http.Get(base + "/cycle")
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("reading response body: %v", err)
		}
		_ = resp.Body.Close()
		if strings.TrimSpace(string(body)) != want {
			t.Errorf("call %d: want %q, got %q", i+1, want, body)
		}
	}
}

func TestHTTPServer_Sequence_SkipsBinaryLiteralWithContentTypeHeader(t *testing.T) {
	// Same binary-literal-template-skip guarantee as the base response path
	// (TestHTTPMatch_Template_SkipsBinaryLiteralWithContentTypeHeader in the
	// engine package), but exercised through a Sequence entry, which has its
	// own call to engine.RenderHTTPBody in the HTTP server.
	raw := "\x89PNG\r\n{{now}}" // valid, executable template syntax that must NOT be rendered
	mocks := []config.HTTPMock{{
		ID:      "logo",
		Request: config.HTTPRequest{Method: "GET", Path: "/logo.png"},
		Sequence: []config.HTTPResponse{
			{
				Status:  200,
				Headers: map[string]string{"Content-Type": "image/png"},
				Body:    config.NewHTTPBodyLiteral(raw),
			},
		},
		SequenceExhausted: "hold_last",
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/logo.png")
	if err != nil {
		t.Fatalf("GET /logo.png: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}
	_ = resp.Body.Close()
	if string(body) != raw {
		t.Fatalf("expected raw binary literal untouched, got %q", body)
	}
}

func TestHTTPServer_Stream_SSE(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "sse",
		Request: config.HTTPRequest{Method: "GET", Path: "/stream"},
		Response: config.HTTPResponse{
			Status:  200,
			Headers: map[string]string{"Content-Type": "text/event-stream"},
			Stream: &config.HTTPStream{
				Events: []config.HTTPStreamEvent{
					{Event: "chunk", ID: "1", Data: `{"chunk":"Hello"}`},
					{Event: "chunk", ID: "2", Data: `{"chunk":" world"}`},
					{Data: "[DONE]"},
				},
			},
		},
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/stream")
	if err != nil {
		t.Fatalf("GET /stream: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("want Content-Type text/event-stream, got %q", ct)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	want := "event: chunk\nid: 1\ndata: {\"chunk\":\"Hello\"}\n\n" +
		"event: chunk\nid: 2\ndata: {\"chunk\":\" world\"}\n\n" +
		"data: [DONE]\n\n"
	if string(body) != want {
		t.Errorf("want SSE body:\n%q\ngot:\n%q", want, body)
	}
}

func TestHTTPServer_Stream_SSE_MultilineData(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "sse-multiline",
		Request: config.HTTPRequest{Method: "GET", Path: "/stream-ml"},
		Response: config.HTTPResponse{
			Status:  200,
			Headers: map[string]string{"Content-Type": "text/event-stream"},
			Stream: &config.HTTPStream{
				Events: []config.HTTPStreamEvent{
					{Data: "line1\nline2"},
				},
			},
		},
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/stream-ml")
	if err != nil {
		t.Fatalf("GET /stream-ml: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(resp.Body)
	want := "data: line1\ndata: line2\n\n"
	if string(body) != want {
		t.Errorf("want multi-line SSE framing:\n%q\ngot:\n%q", want, body)
	}
}

func TestHTTPServer_Stream_PlainChunked(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "chunked",
		Request: config.HTTPRequest{Method: "GET", Path: "/chunked"},
		Response: config.HTTPResponse{
			Status:  200,
			Headers: map[string]string{"Content-Type": "text/plain"},
			Stream: &config.HTTPStream{
				Events: []config.HTTPStreamEvent{
					{Data: "chunk1-"},
					{Data: "chunk2-"},
					{Data: "chunk3"},
				},
			},
		},
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/chunked")
	if err != nil {
		t.Fatalf("GET /chunked: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "chunk1-chunk2-chunk3" {
		t.Errorf("want concatenated raw chunks, got %q", body)
	}
}

func TestHTTPServer_Stream_TemplateRendering(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "sse-template",
		Request: config.HTTPRequest{Method: "GET", Path: "/stream-tpl/{room}"},
		Response: config.HTTPResponse{
			Status:  200,
			Headers: map[string]string{"Content-Type": "text/event-stream"},
			Stream: &config.HTTPStream{
				Events: []config.HTTPStreamEvent{
					{Data: `{"room":"{{.request.params.room}}"}`},
				},
			},
		},
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/stream-tpl/lobby")
	if err != nil {
		t.Fatalf("GET /stream-tpl/lobby: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(resp.Body)
	want := `data: {"room":"lobby"}` + "\n\n"
	if string(body) != want {
		t.Errorf("want templated SSE data, got %q", body)
	}
}

func TestHTTPServer_Stream_EventDelays(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "sse-delay",
		Request: config.HTTPRequest{Method: "GET", Path: "/stream-delay"},
		Response: config.HTTPResponse{
			Status:  200,
			Headers: map[string]string{"Content-Type": "text/event-stream"},
			Stream: &config.HTTPStream{
				Events: []config.HTTPStreamEvent{
					{Data: "a", Delay: config.Duration{Duration: 30 * time.Millisecond}},
					{Data: "b", Delay: config.Duration{Duration: 30 * time.Millisecond}},
				},
			},
		},
	}}
	base := startTestServer(t, mocks, nil)

	start := time.Now()
	resp, err := http.Get(base + "/stream-delay")
	if err != nil {
		t.Fatalf("GET /stream-delay: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	_, _ = io.ReadAll(resp.Body)
	elapsed := time.Since(start)
	if elapsed < 50*time.Millisecond {
		t.Errorf("expected at least ~60ms of cumulative event delay, took %v", elapsed)
	}
}

func TestHTTPServer_Stream_IgnoredWhenSequenceConfigured(t *testing.T) {
	// Sequence takes priority over Stream when both are configured on the
	// base response (streaming is an alternative to Sequence, not combined).
	mocks := []config.HTTPMock{{
		ID:      "seq-and-stream",
		Request: config.HTTPRequest{Method: "GET", Path: "/seq-stream"},
		Response: config.HTTPResponse{
			Status:  200,
			Headers: map[string]string{"Content-Type": "text/event-stream"},
			Stream: &config.HTTPStream{
				Events: []config.HTTPStreamEvent{{Data: "should-not-appear"}},
			},
		},
		Sequence: []config.HTTPResponse{
			{Status: 200, Body: config.NewHTTPBodyLiteral("static-sequence-body")},
		},
		SequenceExhausted: "hold_last",
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/seq-stream")
	if err != nil {
		t.Fatalf("GET /seq-stream: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "static-sequence-body" {
		t.Errorf("want sequence body to take priority over stream, got %q", body)
	}
}

func TestHTTPServer_Stream_DefaultsContentTypeWhenUnset(t *testing.T) {
	// Guards against reflected XSS: a plain (non-SSE) stream with templated,
	// request-derived data must not be served with a browser-sniffable
	// Content-Type when the mock didn't set one explicitly.
	mocks := []config.HTTPMock{{
		ID:      "chunked-no-ct",
		Request: config.HTTPRequest{Method: "GET", Path: "/chunked-no-ct"},
		Response: config.HTTPResponse{
			Status: 200,
			Stream: &config.HTTPStream{
				Events: []config.HTTPStreamEvent{{Data: "raw-chunk"}},
			},
		},
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/chunked-no-ct")
	if err != nil {
		t.Fatalf("GET /chunked-no-ct: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if ct := resp.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("want default Content-Type application/octet-stream, got %q", ct)
	}
	if nosniff := resp.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Errorf("want X-Content-Type-Options: nosniff, got %q", nosniff)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "raw-chunk" {
		t.Errorf("want raw-chunk, got %q", body)
	}
}

func TestHTTPServer_NoSniffHeaderSetOnEveryResponse(t *testing.T) {
	// X-Content-Type-Options: nosniff is defense-in-depth against a browser
	// (or Go's own http server) MIME-sniffing an ambiguous response body
	// into being treated as HTML, regardless of the matched mock's own
	// Content-Type — so it must be present on ordinary responses too, not
	// just streamed ones (see TestHTTPServer_Stream_DefaultsContentTypeWhenUnset).
	mocks := []config.HTTPMock{{
		ID:      "plain",
		Request: config.HTTPRequest{Method: "GET", Path: "/plain"},
		Response: config.HTTPResponse{
			Status: 200,
			Body:   config.HTTPBody{Literal: `{"ok":true}`},
		},
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/plain")
	if err != nil {
		t.Fatalf("GET /plain: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if nosniff := resp.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Errorf("want X-Content-Type-Options: nosniff, got %q", nosniff)
	}

	// Also check an unmatched request still gets the header.
	resp2, err := http.Get(base + "/does-not-exist")
	if err != nil {
		t.Fatalf("GET /does-not-exist: %v", err)
	}
	defer resp2.Body.Close() //nolint:errcheck
	if nosniff := resp2.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Errorf("want X-Content-Type-Options: nosniff on unmatched request, got %q", nosniff)
	}
}

func TestHTTPServer_Stream_KeepOpen_ListAndPush(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "keep-open-sse",
		Request: config.HTTPRequest{Method: "GET", Path: "/keep-open"},
		Response: config.HTTPResponse{
			Status:  200,
			Headers: map[string]string{"Content-Type": "text/event-stream"},
			Stream: &config.HTTPStream{
				KeepOpen: true,
				Events:   []config.HTTPStreamEvent{{Data: `{"n":1}`}},
			},
		},
	}}
	base, srv := startTestServerWithHandle(t, mocks, nil)

	resp, err := http.Get(base + "/keep-open")
	if err != nil {
		t.Fatalf("GET /keep-open: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	r := bufio.NewReader(resp.Body)

	readEvent := func() string {
		t.Helper()
		var lines []string
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatalf("reading SSE line: %v", err)
			}
			if line == "\n" {
				return strings.Join(lines, "\n")
			}
			lines = append(lines, strings.TrimRight(line, "\n"))
		}
	}

	if got := readEvent(); got != `data: {"n":1}` {
		t.Fatalf("want configured event, got %q", got)
	}

	var info []streamregistry.Info
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		info = srv.ListStreams()
		if len(info) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(info) != 1 {
		t.Fatalf("want 1 active stream after configured events are exhausted, got %d", len(info))
	}
	if info[0].Protocol != "http" || info[0].MockID != "keep-open-sse" {
		t.Errorf("want protocol=http mockID=keep-open-sse, got %+v", info[0])
	}

	n, err := srv.PushStream("", "", "keep-open-sse", `{"n":2}`)
	if err != nil || n != 1 {
		t.Fatalf("PushStream: n=%d err=%v", n, err)
	}
	if got := readEvent(); got != `data: {"n":2}` {
		t.Fatalf("want pushed event, got %q", got)
	}

	n, err = srv.CloseStream("", "", "keep-open-sse", "")
	if err != nil || n != 1 {
		t.Fatalf("CloseStream: n=%d err=%v", n, err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading remaining body after close: %v", err)
	}
	if len(body) != 0 {
		t.Errorf("want no further data after a clean close, got %q", body)
	}
}

func TestHTTPServer_Stream_KeepOpen_CloseWithError(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "keep-open-err",
		Request: config.HTTPRequest{Method: "GET", Path: "/keep-open-err"},
		Response: config.HTTPResponse{
			Status:  200,
			Headers: map[string]string{"Content-Type": "text/event-stream"},
			Stream: &config.HTTPStream{
				KeepOpen: true,
				Events:   []config.HTTPStreamEvent{{Data: "hello"}},
			},
		},
	}}
	base, srv := startTestServerWithHandle(t, mocks, nil)

	resp, err := http.Get(base + "/keep-open-err")
	if err != nil {
		t.Fatalf("GET /keep-open-err: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(srv.ListStreams()) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := srv.CloseStream("", "", "keep-open-err", "boom"); err != nil {
		t.Fatalf("CloseStream: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	if !strings.Contains(string(body), "hello") || !strings.Contains(string(body), "event: error") ||
		!strings.Contains(string(body), "data: boom") {
		t.Errorf("want configured event plus an SSE error event with boom, got %q", body)
	}
}

func TestHTTPServer_Stream_DefaultKeepOpenFalseEndsResponse(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "no-keep-open",
		Request: config.HTTPRequest{Method: "GET", Path: "/no-keep-open"},
		Response: config.HTTPResponse{
			Status:  200,
			Headers: map[string]string{"Content-Type": "text/event-stream"},
			Stream: &config.HTTPStream{
				Events: []config.HTTPStreamEvent{{Data: "only-event"}},
			},
		},
	}}
	base, srv := startTestServerWithHandle(t, mocks, nil)

	resp, err := http.Get(base + "/no-keep-open")
	if err != nil {
		t.Fatalf("GET /no-keep-open: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	if !strings.Contains(string(body), "only-event") {
		t.Errorf("want configured event, got %q", body)
	}
	if got := srv.ListStreams(); len(got) != 0 {
		t.Errorf("want no registered streams for a non-keep_open stream, got %d", len(got))
	}
}

func TestHTTPServer_PerMockFault(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "fragile",
		Request:  config.HTTPRequest{Method: "GET", Path: "/fragile"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"ok":true}`)},
		Fault:    &config.MockFault{StatusOverride: 503, ErrorRate: 0},
	}}
	base := startTestServer(t, mocks, nil)

	resp, _ := http.Get(base + "/fragile")
	_ = resp.Body.Close()
	if resp.StatusCode != 503 {
		t.Errorf("expected per-mock fault to override to 503, got %d", resp.StatusCode)
	}
}

func TestHTTPServer_CallCount(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "counted",
		Request:  config.HTTPRequest{Method: "GET", Path: "/counted"},
		Response: config.HTTPResponse{Status: 200},
	}}
	base, srv := startTestServerWithServer(t, mocks, nil)

	if n := srv.CallCount("counted"); n != 0 {
		t.Fatalf("expected 0 calls initially, got %d", n)
	}

	for i := 0; i < 3; i++ {
		resp, _ := http.Get(base + "/counted")
		_ = resp.Body.Close()
	}

	if n := srv.CallCount("counted"); n != 3 {
		t.Fatalf("expected 3 calls, got %d", n)
	}

	srv.ResetCallCounts()
	if n := srv.CallCount("counted"); n != 0 {
		t.Fatalf("expected 0 after reset, got %d", n)
	}
}

func TestHTTPServer_QueryParamTemplate_InBody(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "echo-param",
		Request:  config.HTTPRequest{Method: "GET", Path: "/echo"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"param":"{{.query.foo}}"}`)},
	}}
	base := startTestServer(t, mocks, nil)

	resp, err := http.Get(base + "/echo?foo=bar")
	if err != nil {
		t.Fatalf("GET error: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("ReadAll error: %v", err)
	}
	if string(body) != `{"param":"bar"}` {
		t.Errorf("unexpected body: %q", body)
	}
}

func TestHTTPServer_QueryParamTemplate_InHeader(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "oauth-authorize",
		Request: config.HTTPRequest{Method: "GET", Path: "/oauth2/authorize"},
		Response: config.HTTPResponse{
			Status: 302,
			Headers: map[string]string{
				"Location": "{{.query.redirect_uri}}?code=abc&state={{.query.state}}",
			},
		},
	}}
	base := startTestServer(t, mocks, nil)

	client := &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Get(base + "/oauth2/authorize?redirect_uri=http://app.example.com/cb&state=xyzabc")
	if err != nil {
		t.Fatalf("GET error: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != 302 {
		t.Errorf("want 302, got %d", resp.StatusCode)
	}
	want := "http://app.example.com/cb?code=abc&state=xyzabc"
	if got := resp.Header.Get("Location"); got != want {
		t.Errorf("want Location %q, got %q", want, got)
	}
}

func TestHTTPServer_OAuthAuthorize_QueryParamMatching(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID: "oauth-code",
			Request: config.HTTPRequest{
				Method: "GET",
				Path:   "/oauth/authorize",
				Query: map[string]string{
					"response_type": "code",
					"client_id":     "my-client",
					"redirect_uri":  "*",
					"state":         "*",
				},
			},
			Response: config.HTTPResponse{
				Status: 302,
				Headers: map[string]string{
					"Location": "{{.query.redirect_uri}}?code=testcode&state={{.query.state}}",
				},
			},
		},
		{
			ID:       "oauth-bad-client",
			Request:  config.HTTPRequest{Method: "GET", Path: "/oauth/authorize"},
			Response: config.HTTPResponse{Status: 400, Body: config.NewHTTPBodyLiteral(`{"error":"unauthorized_client"}`)},
		},
	}
	base := startTestServer(t, mocks, nil)

	client := &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	// Valid request — should redirect with code and reflected state
	resp, err := client.Get(base + "/oauth/authorize?response_type=code&client_id=my-client&redirect_uri=https://app.example.com/cb&state=s42")
	if err != nil {
		t.Fatalf("GET error: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != 302 {
		t.Errorf("want 302, got %d", resp.StatusCode)
	}
	wantLoc := "https://app.example.com/cb?code=testcode&state=s42"
	if got := resp.Header.Get("Location"); got != wantLoc {
		t.Errorf("want Location %q, got %q", wantLoc, got)
	}

	// Wrong client_id — should fall through to the 400 mock
	resp2, err := client.Get(base + "/oauth/authorize?response_type=code&client_id=evil&redirect_uri=https://evil.example.com&state=x")
	if err != nil {
		t.Fatalf("GET error: %v", err)
	}
	defer resp2.Body.Close() //nolint:errcheck
	if resp2.StatusCode != 400 {
		t.Errorf("want 400 for bad client, got %d", resp2.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// TLS tests
// ---------------------------------------------------------------------------

func startTLSTestServer(t *testing.T, mocks []config.HTTPMock) (string, *http.Client) {
	t.Helper()

	dir := t.TempDir()
	certFile := dir + "/cert.pem"
	keyFile := dir + "/key.pem"
	if err := testutil.WriteSelfSignedCert(certFile, keyFile); err != nil {
		t.Fatalf("generate cert: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	cfg := &config.HTTPConfig{
		Enabled: true,
		Port:    port,
		TLS:     &config.TLSConfig{Enabled: true, CertFile: certFile, KeyFile: keyFile},
		Mocks:   mocks,
	}
	store := state.New()
	sc := scenarios.New(nil)
	log := logger.New(100)
	srv := httpserver.New(cfg, store, sc, log, nil)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck

	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		},
	}
	base := fmt.Sprintf("https://127.0.0.1:%d", port)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get(base + "/")
		if err == nil {
			_ = resp.Body.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return base, client
}

func TestHTTPServer_TLS(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "ping",
		Request:  config.HTTPRequest{Method: "GET", Path: "/ping"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("pong")},
	}}
	base, client := startTLSTestServer(t, mocks)

	resp, err := client.Get(base + "/ping")
	if err != nil {
		t.Fatalf("GET /ping over TLS: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != 200 {
		t.Errorf("want 200, got %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if string(body) != "pong" {
		t.Errorf("want 'pong', got %q", body)
	}
}

// ---------------------------------------------------------------------------
// Concurrency / race-detector tests
// ---------------------------------------------------------------------------

func TestHTTPServer_SetMocks_ConcurrentAccess(t *testing.T) {
	base, srv := startTestServerWithServer(t, []config.HTTPMock{{
		ID:       "m1",
		Request:  config.HTTPRequest{Method: "GET", Path: "/"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("ok")},
	}}, nil)

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				srv.SetMocks([]config.HTTPMock{{
					ID:       "m",
					Request:  config.HTTPRequest{Method: "GET", Path: "/"},
					Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("updated")},
				}})
			}
		}()
	}
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				resp, err := http.Get(base + "/")
				if err == nil {
					_ = resp.Body.Close()
				}
			}
		}()
	}
	wg.Wait()
}

func TestHTTPServer_HTTPFault_CustomStatus(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "ok",
		Request:  config.HTTPRequest{Method: "GET", Path: "/ok"},
		Response: config.HTTPResponse{Status: 200},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)
	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{Status: http.StatusTeapot, ErrorRate: 0}})
	resp, err := http.Get(base + "/ok")
	if err != nil {
		t.Fatalf("get /ok: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusTeapot {
		t.Fatalf("HTTP fault should override to 418, got %d", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// Latency-only fault — should NOT alter the response status/body
// ---------------------------------------------------------------------------

func TestHTTPServer_GlobalFault_DelayOnly_NoStatusOverride(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "ok",
		Request:  config.HTTPRequest{Method: "GET", Path: "/ok"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"ok":true}`)},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	// Set a delay-only fault (no status, no body).
	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{
		Delay: config.Duration{Duration: 50 * time.Millisecond},
	}})
	t0 := time.Now()
	resp, _ := http.Get(base + "/ok")
	elapsed := time.Since(t0)
	defer resp.Body.Close() //nolint:errcheck

	// Delay should be applied.
	if elapsed < 40*time.Millisecond {
		t.Errorf("expected latency ≥40ms, got %v", elapsed)
	}
	// Status must stay 200 — NOT 503.
	if resp.StatusCode != 200 {
		t.Errorf("delay-only fault must not override status: want 200, got %d", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// HTTPFault with custom response headers
// ---------------------------------------------------------------------------

func TestHTTPServer_GlobalFault_Headers(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "ok",
		Request:  config.HTTPRequest{Method: "GET", Path: "/ok"},
		Response: config.HTTPResponse{Status: 200},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{
		Status:  http.StatusTooManyRequests,
		Headers: map[string]string{"Retry-After": "60"},
	}})
	resp, err := http.Get(base + "/ok")
	if err != nil {
		t.Fatalf("get /ok: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("want 429, got %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Retry-After"); got != "60" {
		t.Errorf("want Retry-After: 60, got %q", got)
	}
}

func TestHTTPServer_GlobalFault_ServiceUnavailable_WithRetryAfter(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "ok",
		Request:  config.HTTPRequest{Method: "GET", Path: "/ok"},
		Response: config.HTTPResponse{Status: 200},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{
		Status:  http.StatusServiceUnavailable,
		Body:    `{"error":"maintenance"}`,
		Headers: map[string]string{"Retry-After": "120", "X-Reason": "maintenance"},
	}})
	resp, _ := http.Get(base + "/ok")
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != 503 {
		t.Errorf("want 503, got %d", resp.StatusCode)
	}
	if !strings.Contains(string(b), "maintenance") {
		t.Errorf("want maintenance body, got %q", string(b))
	}
	if resp.Header.Get("Retry-After") != "120" {
		t.Errorf("want Retry-After: 120, got %q", resp.Header.Get("Retry-After"))
	}
	if resp.Header.Get("X-Reason") != "maintenance" {
		t.Errorf("want X-Reason: maintenance, got %q", resp.Header.Get("X-Reason"))
	}
}

// ---------------------------------------------------------------------------
// Per-mock fault with custom headers
// ---------------------------------------------------------------------------

func TestHTTPServer_PerMockFault_Headers(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "rate-limited",
		Request:  config.HTTPRequest{Method: "GET", Path: "/api/resource"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"data":"value"}`)},
		Fault: &config.MockFault{
			StatusOverride: http.StatusTooManyRequests,
			Body:           `{"error":"rate limited"}`,
			Headers:        map[string]string{"Retry-After": "30", "X-RateLimit-Limit": "100"},
			ErrorRate:      0, // always inject
		},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	resp, err := http.Get(base + "/api/resource")
	if err != nil {
		t.Fatalf("get /api/resource: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("want 429, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") != "30" {
		t.Errorf("want Retry-After: 30, got %q", resp.Header.Get("Retry-After"))
	}
	if resp.Header.Get("X-RateLimit-Limit") != "100" {
		t.Errorf("want X-RateLimit-Limit: 100, got %q", resp.Header.Get("X-RateLimit-Limit"))
	}
}

// ---------------------------------------------------------------------------
// Delay + error combined — both latency and status override fire together
// ---------------------------------------------------------------------------

func TestHTTPServer_GlobalFault_DelayAndStatus(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "ok",
		Request:  config.HTTPRequest{Method: "GET", Path: "/ok"},
		Response: config.HTTPResponse{Status: 200},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{
		Delay:  config.Duration{Duration: 50 * time.Millisecond},
		Status: http.StatusBadGateway,
	}})
	t0 := time.Now()
	resp, _ := http.Get(base + "/ok")
	elapsed := time.Since(t0)
	defer resp.Body.Close() //nolint:errcheck

	if elapsed < 40*time.Millisecond {
		t.Errorf("expected latency ≥40ms, got %v", elapsed)
	}
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("want 502, got %d", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// Non-error status codes (1xx/2xx/3xx) — no default body injection
// ---------------------------------------------------------------------------

func TestHTTPServer_GlobalFault_Redirect(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "old",
		Request:  config.HTTPRequest{Method: "GET", Path: "/old"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("original")},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{
		Status:  http.StatusMovedPermanently,
		Headers: map[string]string{"Location": "/new"},
	}})

	// Use a non-redirecting client to inspect the raw 301.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, _ := client.Get(base + "/old")
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusMovedPermanently {
		t.Errorf("want 301, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Location") != "/new" {
		t.Errorf("want Location: /new, got %q", resp.Header.Get("Location"))
	}
	// No default error body should be injected for a 3xx status.
	if strings.Contains(string(b), "fault injected") {
		t.Errorf("3xx fault must not inject error body, got: %q", string(b))
	}
}

func TestHTTPServer_GlobalFault_TemporaryRedirect(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "resource",
		Request:  config.HTTPRequest{Method: "GET", Path: "/resource"},
		Response: config.HTTPResponse{Status: 200},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{
		Status:  http.StatusTemporaryRedirect,
		Headers: map[string]string{"Location": "/resource/v2"},
	}})

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, _ := client.Get(base + "/resource")
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusTemporaryRedirect {
		t.Errorf("want 307, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Location") != "/resource/v2" {
		t.Errorf("want Location: /resource/v2, got %q", resp.Header.Get("Location"))
	}
}

func TestHTTPServer_GlobalFault_ArbitraryStatusCode(t *testing.T) { // Any integer status code can be injected — test a few representative values.
	cases := []struct {
		status int
		name   string
	}{
		{http.StatusUnauthorized, "401"},
		{http.StatusForbidden, "403"},
		{http.StatusNotFound, "404"},
		{http.StatusMethodNotAllowed, "405"},
		{http.StatusConflict, "409"},
		{http.StatusUnprocessableEntity, "422"},
		{http.StatusTooManyRequests, "429"},
		{http.StatusInternalServerError, "500"},
		{http.StatusBadGateway, "502"},
		{http.StatusGatewayTimeout, "504"},
	}

	mocks := []config.HTTPMock{{
		ID:       "ok",
		Request:  config.HTTPRequest{Method: "GET", Path: "/ok"},
		Response: config.HTTPResponse{Status: 200},
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sc := scenarios.New(nil)
			base := startTestServer(t, mocks, sc)
			sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{Status: tc.status}})
			resp, _ := http.Get(base + "/ok")
			_ = resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Errorf("want %d, got %d", tc.status, resp.StatusCode)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Connection abort (TCP reset) — client gets no response
// ---------------------------------------------------------------------------

func TestHTTPServer_GlobalFault_Abort(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "ok",
		Request:  config.HTTPRequest{Method: "GET", Path: "/ok"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"ok":true}`)},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{Abort: true}})

	resp, err := http.Get(base + "/ok")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected connection error (abort), got a valid response")
	}
	// The client should receive an EOF / connection-reset error, not a response.
}

func TestHTTPServer_GlobalFault_Abort_WithDelay(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "ok",
		Request:  config.HTTPRequest{Method: "GET", Path: "/ok"},
		Response: config.HTTPResponse{Status: 200},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{
		Delay: config.Duration{Duration: 50 * time.Millisecond},
		Abort: true,
	}})

	t0 := time.Now()
	resp, err := http.Get(base + "/ok")
	elapsed := time.Since(t0)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected connection error after delay, got valid response")
	}
	if elapsed < 40*time.Millisecond {
		t.Errorf("expected delay ≥40ms before abort, got %v", elapsed)
	}
}

func TestHTTPServer_GlobalFault_Abort_Cleared(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "ok",
		Request:  config.HTTPRequest{Method: "GET", Path: "/ok"},
		Response: config.HTTPResponse{Status: 200},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{Abort: true}})
	if _, err := http.Get(base + "/ok"); err == nil {
		t.Fatal("expected abort error while fault is active")
	}

	sc.ClearDirectFaults()
	resp, err := http.Get(base + "/ok")
	if err != nil {
		t.Fatalf("after clearing abort fault: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("after clear: want 200, got %d", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// Truncated response — client gets partial body then unexpected EOF
// ---------------------------------------------------------------------------

func TestHTTPServer_GlobalFault_TruncateBody(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "data",
		Request:  config.HTTPRequest{Method: "GET", Path: "/data"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"result":"complete-payload-here"}`)},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{TruncateBody: 5}})

	// Use a raw connection to bypass Go's http client which buffers errors.
	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close() //nolint:errcheck

	_, _ = fmt.Fprintf(conn, "GET /data HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")

	var buf strings.Builder
	tmp := make([]byte, 1024)
	for {
		n, readErr := conn.Read(tmp)
		buf.Write(tmp[:n])
		if readErr != nil {
			break // EOF or reset — expected
		}
	}
	got := buf.String()
	// Should have received some bytes but not the full body.
	if !strings.Contains(got, "HTTP/1.1 200") {
		t.Errorf("expected HTTP 200 in truncated response, got: %q", got)
	}
	if strings.Contains(got, "complete-payload-here") {
		t.Error("full body must not be present in truncated response")
	}
	// The truncated response is written directly to the hijacked connection,
	// bypassing w.Header() (and thus noSniffMiddleware) entirely, so it must
	// set X-Content-Type-Options: nosniff itself.
	if !strings.Contains(got, "X-Content-Type-Options: nosniff") {
		t.Error("truncated response must set X-Content-Type-Options: nosniff")
	}
}

func TestHTTPServer_GlobalFault_TruncateBody_NoDuplicateHeaders(t *testing.T) {
	// The mock's own response always sets Content-Type, and a fault may also
	// set arbitrary extra headers (config.HTTPFault.Headers) — including,
	// in principle, a key that collides with the hardcoded Content-Type/
	// X-Content-Type-Options trailer truncateResponse's hijack branch always
	// writes. Neither must be duplicated in the raw response.
	mocks := []config.HTTPMock{{
		ID:       "data",
		Request:  config.HTTPRequest{Method: "GET", Path: "/data"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"result":"complete-payload-here"}`)},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{
		TruncateBody: 5,
		Headers: map[string]string{
			"X-Content-Type-Options": "should-not-appear",
			"Content-Type":           "text/plain",
			"Content-Length":         "9999",
		},
	}})

	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close() //nolint:errcheck

	_, _ = fmt.Fprintf(conn, "GET /data HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")

	var buf strings.Builder
	tmp := make([]byte, 1024)
	for {
		n, readErr := conn.Read(tmp)
		buf.Write(tmp[:n])
		if readErr != nil {
			break
		}
	}
	got := buf.String()
	if n := strings.Count(got, "X-Content-Type-Options:"); n != 1 {
		t.Errorf("want exactly one X-Content-Type-Options header, got %d in: %q", n, got)
	}
	if n := strings.Count(got, "Content-Type:"); n != 1 {
		t.Errorf("want exactly one Content-Type header, got %d in: %q", n, got)
	}
	if n := strings.Count(got, "Content-Length:"); n != 1 {
		t.Errorf("want exactly one Content-Length header (not a caller-supplied duplicate), got %d in: %q", n, got)
	}
	if strings.Contains(got, "9999") {
		t.Error("fault-supplied Content-Length value must not leak into the response")
	}
	if strings.Contains(got, "should-not-appear") {
		t.Error("fault-supplied X-Content-Type-Options value must not leak into the response")
	}
}

func TestHTTPServer_GlobalFault_TruncateBody_NoTransferEncodingSmuggling(t *testing.T) {
	// A mock/fault may declare its own Transfer-Encoding header (e.g.
	// simulating a chunked backend). The hijacked branch's body is always
	// written raw (never actually chunk-encoded) and always appends its own
	// Content-Length trailer, so a response carrying both Transfer-Encoding
	// and Content-Length would be a request/response-smuggling vector
	// (RFC 7230 §3.3.3) for any intermediary — Transfer-Encoding must be
	// dropped from the raw response entirely.
	mocks := []config.HTTPMock{{
		ID:      "data",
		Request: config.HTTPRequest{Method: "GET", Path: "/data"},
		Response: config.HTTPResponse{
			Status: 200,
			Body:   config.NewHTTPBodyLiteral(`{"result":"complete-payload-here"}`),
			Headers: map[string]string{
				"Transfer-Encoding": "chunked",
			},
		},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{TruncateBody: 5}})

	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close() //nolint:errcheck

	_, _ = fmt.Fprintf(conn, "GET /data HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")

	var buf strings.Builder
	tmp := make([]byte, 1024)
	for {
		n, readErr := conn.Read(tmp)
		buf.Write(tmp[:n])
		if readErr != nil {
			break
		}
	}
	got := buf.String()
	if strings.Contains(got, "Transfer-Encoding") {
		t.Errorf("response must not carry Transfer-Encoding alongside the hardcoded Content-Length, got: %q", got)
	}
	if n := strings.Count(got, "Content-Length:"); n != 1 {
		t.Errorf("want exactly one Content-Length header, got %d in: %q", n, got)
	}
}

func TestHTTPServer_GlobalFault_TruncateBody_NoHeaderInjection(t *testing.T) {
	// The hijacked branch hand-writes raw HTTP/1.1 header lines to the
	// socket, bypassing net/http's own CRLF-stripping header writer. A
	// header value reaching this path carrying a literal CR/LF (e.g. from a
	// templated header that echoes request-derived data) must not be able
	// to inject an extra header line or split the response.
	mocks := []config.HTTPMock{{
		ID:      "data",
		Request: config.HTTPRequest{Method: "GET", Path: "/data"},
		Response: config.HTTPResponse{
			Status: 200,
			Body:   config.NewHTTPBodyLiteral(`{"result":"complete-payload-here"}`),
			Headers: map[string]string{
				"X-Echo": "foo\r\nSet-Cookie: pwned=1",
			},
		},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{TruncateBody: 5}})

	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close() //nolint:errcheck

	_, _ = fmt.Fprintf(conn, "GET /data HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")

	var buf strings.Builder
	tmp := make([]byte, 1024)
	for {
		n, readErr := conn.Read(tmp)
		buf.Write(tmp[:n])
		if readErr != nil {
			break
		}
	}
	got := buf.String()
	if strings.Contains(got, "\r\nSet-Cookie:") {
		t.Errorf("header value containing CRLF must not inject an extra header line, got: %q", got)
	}
	if n := strings.Count(got, "\r\n\r\n"); n != 1 {
		t.Errorf("want exactly one header/body separator (response must not be split), got %d in: %q", n, got)
	}
}

func TestHTTPServer_GlobalFault_TruncateBody_WithStatus(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "data",
		Request:  config.HTTPRequest{Method: "GET", Path: "/data"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"result":"value"}`)},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	// Truncate a 500 error response after 3 bytes.
	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{
		Status:       http.StatusInternalServerError,
		Body:         `{"error":"server-exploded"}`,
		TruncateBody: 3,
	}})

	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close() //nolint:errcheck

	_, _ = fmt.Fprintf(conn, "GET /data HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")

	var buf strings.Builder
	tmp := make([]byte, 2048)
	for {
		n, readErr := conn.Read(tmp)
		buf.Write(tmp[:n])
		if readErr != nil {
			break
		}
	}
	got := buf.String()
	if !strings.Contains(got, "HTTP/1.1 500") {
		t.Errorf("expected HTTP 500 header in truncated response, got: %q", got)
	}
	if strings.Contains(got, "server-exploded") {
		t.Error("full body must not appear in truncated response")
	}
}

func TestHTTPServer_GlobalFault_TruncateBody_PreservesRealContentType(t *testing.T) {
	// The hijacked-connection branch of truncateResponse used to always
	// hardcode "Content-Type: application/json" regardless of what the mock
	// actually declared. Verify a non-JSON mock's Content-Type survives.
	mocks := []config.HTTPMock{{
		ID:      "page",
		Request: config.HTTPRequest{Method: "GET", Path: "/page"},
		Response: config.HTTPResponse{
			Status:  200,
			Body:    config.NewHTTPBodyLiteral(`<html><body>hi</body></html>`),
			Headers: map[string]string{"Content-Type": "text/html"},
		},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{TruncateBody: 5}})

	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close() //nolint:errcheck

	_, _ = fmt.Fprintf(conn, "GET /page HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")

	var buf strings.Builder
	tmp := make([]byte, 2048)
	for {
		n, readErr := conn.Read(tmp)
		buf.Write(tmp[:n])
		if readErr != nil {
			break
		}
	}
	got := buf.String()
	if !strings.Contains(got, "Content-Type: text/html") {
		t.Errorf("want mock's real Content-Type (text/html) preserved, got: %q", got)
	}
	if strings.Contains(got, "Content-Type: application/json") {
		t.Error("truncated response must not silently relabel a non-JSON body as application/json")
	}
	if !strings.Contains(got, "X-Content-Type-Options: nosniff") {
		t.Error("truncated response must still set X-Content-Type-Options: nosniff")
	}
}

// ---------------------------------------------------------------------------
// Authentication tests
// ---------------------------------------------------------------------------

func TestHTTPServer_BearerAuth(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID: "authenticated",
			Request: config.HTTPRequest{
				Method: "GET",
				Path:   "/secure",
				Auth:   &config.HTTPAuth{Type: "bearer", Token: "mysecret"},
			},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"ok":true}`)},
		},
		{
			ID:       "unauthenticated",
			Request:  config.HTTPRequest{Method: "GET", Path: "/secure"},
			Response: config.HTTPResponse{Status: 401, Body: config.NewHTTPBodyLiteral(`{"error":"unauthorized"}`)},
		},
	}
	base := startTestServer(t, mocks, nil)
	client := &http.Client{}

	// Valid token → 200.
	req, _ := http.NewRequest("GET", base+"/secure", nil)
	req.Header.Set("Authorization", "Bearer mysecret")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("expected 200 with valid token, got %d", resp.StatusCode)
	}

	// Wrong token → fallback 401.
	req2, _ := http.NewRequest("GET", base+"/secure", nil)
	req2.Header.Set("Authorization", "Bearer wrong")
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != 401 {
		t.Errorf("expected 401 with wrong token, got %d", resp2.StatusCode)
	}

	// No token → fallback 401.
	resp3, err := client.Get(base + "/secure")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp3.Body.Close()
	if resp3.StatusCode != 401 {
		t.Errorf("expected 401 with no token, got %d", resp3.StatusCode)
	}
}

func TestHTTPServer_BasicAuth(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID: "admin",
			Request: config.HTTPRequest{
				Method: "GET",
				Path:   "/admin",
				Auth:   &config.HTTPAuth{Type: "basic", Username: "admin", Password: "s3cret"},
			},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"ok":true}`)},
		},
		{
			ID:       "admin-unauth",
			Request:  config.HTTPRequest{Method: "GET", Path: "/admin"},
			Response: config.HTTPResponse{Status: 401, Body: config.NewHTTPBodyLiteral(`{"error":"unauthorized"}`)},
		},
	}
	base := startTestServer(t, mocks, nil)
	client := &http.Client{}

	// Valid credentials → 200.
	req, _ := http.NewRequest("GET", base+"/admin", nil)
	req.SetBasicAuth("admin", "s3cret")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("expected 200 with valid basic auth, got %d", resp.StatusCode)
	}

	// Wrong password → fallback 401.
	req2, _ := http.NewRequest("GET", base+"/admin", nil)
	req2.SetBasicAuth("admin", "wrong")
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != 401 {
		t.Errorf("expected 401 with wrong password, got %d", resp2.StatusCode)
	}
}

func TestHTTPServer_APIKey_Header(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID: "weather",
			Request: config.HTTPRequest{
				Method: "GET",
				Path:   "/weather",
				Auth:   &config.HTTPAuth{Type: "api_key", Header: "X-API-Key", Value: "key-abc"},
			},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"temp":22}`)},
		},
		{
			ID:       "weather-unauth",
			Request:  config.HTTPRequest{Method: "GET", Path: "/weather"},
			Response: config.HTTPResponse{Status: 401, Body: config.NewHTTPBodyLiteral(`{"error":"unauthorized"}`)},
		},
	}
	base := startTestServer(t, mocks, nil)
	client := &http.Client{}

	// Valid key → 200.
	req, _ := http.NewRequest("GET", base+"/weather", nil)
	req.Header.Set("X-API-Key", "key-abc")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("expected 200 with valid API key, got %d", resp.StatusCode)
	}

	// Missing key → fallback 401.
	resp2, err := client.Get(base + "/weather")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != 401 {
		t.Errorf("expected 401 without API key, got %d", resp2.StatusCode)
	}
}

func TestHTTPServer_NTLMHandshake(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID: "ntlm-endpoint",
			Request: config.HTTPRequest{
				Method: "GET",
				Path:   "/ntlm",
				Auth:   &config.HTTPAuth{Type: "ntlm"},
			},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"authenticated":true}`)},
		},
	}
	base := startTestServer(t, mocks, nil)
	client := &http.Client{
		// Do not follow redirects; we need to inspect each response.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// Step 1: no token → 401 + WWW-Authenticate: NTLM.
	resp1, err := client.Get(base + "/ntlm")
	if err != nil {
		t.Fatalf("step1 request failed: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != 401 {
		t.Fatalf("step1: expected 401, got %d", resp1.StatusCode)
	}
	wwwAuth1 := resp1.Header.Get("WWW-Authenticate")
	if wwwAuth1 != "NTLM" {
		t.Errorf("step1: expected WWW-Authenticate: NTLM, got %q", wwwAuth1)
	}

	// Step 2: NTLM type-1 Negotiate token → 401 + WWW-Authenticate: NTLM <challenge>.
	// Minimal type-1 message: NTLMSSP\0 + message-type 1 + flags + workstation/domain (all zeros).
	type1Token := buildNTLMType1Token()
	req2, _ := http.NewRequest("GET", base+"/ntlm", nil)
	req2.Header.Set("Authorization", "NTLM "+type1Token)
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("step2 request failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != 401 {
		t.Fatalf("step2: expected 401, got %d", resp2.StatusCode)
	}
	wwwAuth2 := resp2.Header.Get("WWW-Authenticate")
	if !strings.HasPrefix(wwwAuth2, "NTLM ") {
		t.Errorf("step2: expected WWW-Authenticate: NTLM <token>, got %q", wwwAuth2)
	}

	// Step 3: NTLM type-3 Authenticate token → 200.
	type3Token := buildNTLMType3Token()
	req3, _ := http.NewRequest("GET", base+"/ntlm", nil)
	req3.Header.Set("Authorization", "NTLM "+type3Token)
	resp3, err := client.Do(req3)
	if err != nil {
		t.Fatalf("step3 request failed: %v", err)
	}
	_ = resp3.Body.Close()
	if resp3.StatusCode != 200 {
		t.Fatalf("step3: expected 200, got %d", resp3.StatusCode)
	}
}

// buildNTLMType1Token returns a minimal base64-encoded NTLM type-1 (Negotiate) message.
func buildNTLMType1Token() string {
	msg := make([]byte, 32)
	copy(msg[0:8], "NTLMSSP\x00")
	msg[8] = 0x01 // MessageType = 1
	return base64.StdEncoding.EncodeToString(msg)
}

// buildNTLMType3Token returns a minimal base64-encoded NTLM type-3 (Authenticate) message.
func buildNTLMType3Token() string {
	msg := make([]byte, 32)
	copy(msg[0:8], "NTLMSSP\x00")
	msg[8] = 0x03 // MessageType = 3
	return base64.StdEncoding.EncodeToString(msg)
}

func TestHTTPServer_NTLMDoesNotHijackBearerRequests(t *testing.T) {
	// An NTLM mock and a Bearer mock on the same path must not interfere.
	// A request with a valid Bearer token must reach the Bearer mock, not get
	// hijacked by the NTLM pre-flight handler.
	mocks := []config.HTTPMock{
		{
			ID: "ntlm-mock",
			Request: config.HTTPRequest{
				Method: "GET",
				Path:   "/api/resource",
				Auth:   &config.HTTPAuth{Type: "ntlm"},
			},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"auth":"ntlm"}`)},
		},
		{
			ID: "bearer-mock",
			Request: config.HTTPRequest{
				Method: "GET",
				Path:   "/api/resource",
				Auth:   &config.HTTPAuth{Type: "bearer", Token: "mytoken"},
			},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{"auth":"bearer"}`)},
		},
		{
			ID:       "unauth-mock",
			Request:  config.HTTPRequest{Method: "GET", Path: "/api/resource"},
			Response: config.HTTPResponse{Status: 401, Body: config.NewHTTPBodyLiteral(`{"error":"unauthorized"}`)},
		},
	}
	base := startTestServer(t, mocks, nil)
	client := &http.Client{}

	// Bearer request must reach the bearer mock, not get an NTLM 401.
	req, _ := http.NewRequest("GET", base+"/api/resource", nil)
	req.Header.Set("Authorization", "Bearer mytoken")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("expected 200 for bearer request, got %d (body: %s)", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), `"bearer"`) {
		t.Errorf("expected bearer mock response, got: %s", body)
	}
}

// ---------------------------------------------------------------------------
// Delay jitter (delay_range) and rate_limit fault modes — issue #216
// ---------------------------------------------------------------------------

func TestHTTPServer_GlobalFault_DelayRange(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "fast",
		Request:  config.HTTPRequest{Method: "GET", Path: "/fast"},
		Response: config.HTTPResponse{Status: 200},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{
		DelayRange: &config.DelayRange{
			Min: config.Duration{Duration: 80 * time.Millisecond},
			Max: config.Duration{Duration: 150 * time.Millisecond},
		},
	}})
	defer sc.ClearDirectFaults()

	for i := 0; i < 3; i++ {
		t0 := time.Now()
		resp, err := http.Get(base + "/fast")
		if err != nil {
			t.Fatalf("GET /fast: %v", err)
		}
		_ = resp.Body.Close()
		elapsed := time.Since(t0)
		if elapsed < 60*time.Millisecond {
			t.Errorf("request %d: expected >=~80ms jittered delay, got %v", i, elapsed)
		}
	}
}

func TestHTTPServer_PerMockFault_DelayRange(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:      "slow",
		Request: config.HTTPRequest{Method: "GET", Path: "/slow"},
		Response: config.HTTPResponse{
			Status: 200,
		},
		Fault: &config.MockFault{
			DelayRange: &config.DelayRange{
				Min: config.Duration{Duration: 80 * time.Millisecond},
				Max: config.Duration{Duration: 150 * time.Millisecond},
			},
		},
	}}
	base := startTestServer(t, mocks, nil)

	t0 := time.Now()
	resp, err := http.Get(base + "/slow")
	if err != nil {
		t.Fatalf("GET /slow: %v", err)
	}
	_ = resp.Body.Close()
	elapsed := time.Since(t0)
	if elapsed < 60*time.Millisecond {
		t.Errorf("expected >=~80ms jittered delay, got %v", elapsed)
	}
}

func TestHTTPServer_GlobalFault_RateLimit(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "ok",
		Request:  config.HTTPRequest{Method: "GET", Path: "/ok"},
		Response: config.HTTPResponse{Status: 200},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{
		RateLimit: &config.RateLimitFault{RequestsPerSecond: 2},
	}})
	defer sc.ClearDirectFaults()

	var statuses []int
	for i := 0; i < 3; i++ {
		resp, err := http.Get(base + "/ok")
		if err != nil {
			t.Fatalf("GET /ok (request %d): %v", i, err)
		}
		statuses = append(statuses, resp.StatusCode)
		_ = resp.Body.Close()
	}

	if statuses[0] != 200 || statuses[1] != 200 {
		t.Errorf("first 2 requests within limit should be 200, got %v", statuses)
	}
	if statuses[2] != http.StatusTooManyRequests {
		t.Errorf("3rd request beyond rate limit should be 429, got %d", statuses[2])
	}
}

func TestHTTPServer_GlobalFault_RateLimit_CustomStatusAndBody(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "ok",
		Request:  config.HTTPRequest{Method: "GET", Path: "/ok"},
		Response: config.HTTPResponse{Status: 200},
	}}
	sc := scenarios.New(nil)
	base := startTestServer(t, mocks, sc)

	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{
		RateLimit: &config.RateLimitFault{
			RequestsPerSecond: 1,
			OverLimitStatus:   503,
			Body:              `{"error":"slow_down"}`,
		},
	}})
	defer sc.ClearDirectFaults()

	http.Get(base + "/ok") //nolint:errcheck

	resp, err := http.Get(base + "/ok")
	if err != nil {
		t.Fatalf("GET /ok: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 503 {
		t.Errorf("expected custom over-limit status 503, got %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "slow_down") {
		t.Errorf("expected custom rate-limit body, got: %s", body)
	}
}

func TestHTTPServer_PerMockFault_RateLimit(t *testing.T) {
	mocks := []config.HTTPMock{{
		ID:       "limited",
		Request:  config.HTTPRequest{Method: "GET", Path: "/limited"},
		Response: config.HTTPResponse{Status: 200},
		Fault: &config.MockFault{
			RateLimit: &config.RateLimitFault{RequestsPerSecond: 1},
		},
	}}
	base := startTestServer(t, mocks, nil)

	resp1, _ := http.Get(base + "/limited")
	_ = resp1.Body.Close()
	resp2, _ := http.Get(base + "/limited")
	_ = resp2.Body.Close()

	if resp1.StatusCode != 200 {
		t.Errorf("first request within limit should be 200, got %d", resp1.StatusCode)
	}
	if resp2.StatusCode != http.StatusTooManyRequests {
		t.Errorf("second request beyond limit should be 429, got %d", resp2.StatusCode)
	}
}

func TestHTTPServer_PerMockFault_RateLimit_IndependentPerMock(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID:       "limited-a",
			Request:  config.HTTPRequest{Method: "GET", Path: "/a"},
			Response: config.HTTPResponse{Status: 200},
			Fault:    &config.MockFault{RateLimit: &config.RateLimitFault{RequestsPerSecond: 1}},
		},
		{
			ID:       "limited-b",
			Request:  config.HTTPRequest{Method: "GET", Path: "/b"},
			Response: config.HTTPResponse{Status: 200},
			Fault:    &config.MockFault{RateLimit: &config.RateLimitFault{RequestsPerSecond: 1}},
		},
	}
	base := startTestServer(t, mocks, nil)

	// Exhaust mock a's limit.
	respA1, _ := http.Get(base + "/a")
	_ = respA1.Body.Close()
	respA2, _ := http.Get(base + "/a")
	_ = respA2.Body.Close()
	if respA2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("mock a's 2nd request should be rate limited, got %d", respA2.StatusCode)
	}

	// Mock b should be unaffected — independent rate-limit window.
	respB1, _ := http.Get(base + "/b")
	_ = respB1.Body.Close()
	if respB1.StatusCode != 200 {
		t.Errorf("mock b's first request should not be rate limited (independent from mock a), got %d", respB1.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// Per-listener TLS/mock scoping tests
// ---------------------------------------------------------------------------

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// TestHTTPServer_NamedListener_MockOnlyReachableOnItsOwnListener verifies
// that a mock assigned to a named listener is reachable there, but not on
// the default listener — and that a mock without a Listener stays reachable
// only on the default listener, not the named one.
func TestHTTPServer_NamedListener_MockOnlyReachableOnItsOwnListener(t *testing.T) {
	defaultPort := freePort(t)
	securePort := freePort(t)

	cfg := &config.HTTPConfig{
		Enabled: true,
		Port:    defaultPort,
		Listeners: []config.HTTPListener{
			{Name: "secure", Port: securePort},
		},
		Mocks: []config.HTTPMock{
			{
				ID:       "public",
				Request:  config.HTTPRequest{Method: "GET", Path: "/public"},
				Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("public")},
			},
			{
				ID:       "secret",
				Listener: "secure",
				Request:  config.HTTPRequest{Method: "GET", Path: "/secret"},
				Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("secret")},
			},
		},
	}
	store := state.New()
	sc := scenarios.New(nil)
	log := logger.New(100)
	srv := httpserver.New(cfg, store, sc, log, nil)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck

	defaultBase := fmt.Sprintf("http://127.0.0.1:%d", defaultPort)
	secureBase := fmt.Sprintf("http://127.0.0.1:%d", securePort)
	waitForHTTP(t, defaultBase, 2*time.Second)
	waitForHTTP(t, secureBase, 2*time.Second)

	// "public" (no Listener) is reachable on the default listener...
	resp, err := http.Get(defaultBase + "/public")
	if err != nil {
		t.Fatalf("GET default/public: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != 200 {
		t.Errorf("default/public: want 200, got %d", resp.StatusCode)
	}

	// ...but NOT on the "secure" named listener.
	resp2, err := http.Get(secureBase + "/public")
	if err != nil {
		t.Fatalf("GET secure/public: %v", err)
	}
	defer resp2.Body.Close() //nolint:errcheck
	if resp2.StatusCode != http.StatusNotFound {
		t.Errorf("secure/public: want 404 (not scoped to this listener), got %d", resp2.StatusCode)
	}

	// "secret" (Listener: secure) is reachable on the secure listener...
	resp3, err := http.Get(secureBase + "/secret")
	if err != nil {
		t.Fatalf("GET secure/secret: %v", err)
	}
	defer resp3.Body.Close() //nolint:errcheck
	if resp3.StatusCode != 200 {
		t.Errorf("secure/secret: want 200, got %d", resp3.StatusCode)
	}

	// ...but NOT on the default listener.
	resp4, err := http.Get(defaultBase + "/secret")
	if err != nil {
		t.Fatalf("GET default/secret: %v", err)
	}
	defer resp4.Body.Close() //nolint:errcheck
	if resp4.StatusCode != http.StatusNotFound {
		t.Errorf("default/secret: want 404 (not on default listener), got %d", resp4.StatusCode)
	}
}

// TestHTTPServer_NamedListener_OwnTLS verifies a named listener can carry
// its own TLS config, independent of (and even when) the default listener
// has none.
func TestHTTPServer_NamedListener_OwnTLS(t *testing.T) {
	dir := t.TempDir()
	certFile := dir + "/cert.pem"
	keyFile := dir + "/key.pem"
	if err := testutil.WriteSelfSignedCert(certFile, keyFile); err != nil {
		t.Fatalf("generate cert: %v", err)
	}

	defaultPort := freePort(t)
	securePort := freePort(t)

	cfg := &config.HTTPConfig{
		Enabled: true,
		Port:    defaultPort, // no TLS on the default listener
		Listeners: []config.HTTPListener{
			{
				Name: "secure",
				Port: securePort,
				TLS:  &config.TLSConfig{Enabled: true, CertFile: certFile, KeyFile: keyFile},
			},
		},
		Mocks: []config.HTTPMock{
			{
				ID:       "unscoped",
				Request:  config.HTTPRequest{Method: "GET", Path: "/ping"},
				Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("pong-default")},
			},
			{
				ID:       "ping",
				Listener: "secure",
				Request:  config.HTTPRequest{Method: "GET", Path: "/ping"},
				Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("pong")},
			},
		},
	}
	store := state.New()
	sc := scenarios.New(nil)
	log := logger.New(100)
	srv := httpserver.New(cfg, store, sc, log, nil)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck

	// Plain HTTP works against the default (non-TLS) listener.
	defaultBase := fmt.Sprintf("http://127.0.0.1:%d", defaultPort)
	waitForHTTP(t, defaultBase, 2*time.Second)
	resp, err := http.Get(defaultBase + "/ping")
	if err != nil {
		t.Fatalf("GET default/ping (plain): %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != 200 {
		t.Errorf("default/ping: want 200, got %d", resp.StatusCode)
	}

	// The "secure" listener requires TLS: a plain HTTP request against it
	// must not get our mock's normal 200 response (Go's http.Server detects
	// a plain-text request on a TLS listener and answers 400 itself rather
	// than returning a connection error).
	plainResp, plainErr := http.Get(fmt.Sprintf("http://127.0.0.1:%d/ping", securePort))
	if plainErr == nil {
		defer plainResp.Body.Close() //nolint:errcheck
		if plainResp.StatusCode == 200 {
			t.Fatal("expected a plain HTTP request to the TLS-only listener to be rejected, got 200")
		}
	}

	// A TLS client (skipping verification, since it's self-signed) can
	// reach "secure".
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		},
	}
	secureBase := fmt.Sprintf("https://127.0.0.1:%d", securePort)
	deadline := time.Now().Add(2 * time.Second)
	var tlsResp *http.Response
	var tlsErr error
	for time.Now().Before(deadline) {
		tlsResp, tlsErr = client.Get(secureBase + "/ping")
		if tlsErr == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if tlsErr != nil {
		t.Fatalf("GET secure/ping (TLS): %v", tlsErr)
	}
	defer tlsResp.Body.Close() //nolint:errcheck
	if tlsResp.StatusCode != 200 {
		t.Errorf("secure/ping: want 200, got %d", tlsResp.StatusCode)
	}
}

// TestHTTPServer_Start_ClosesEarlierListenersWhenLaterOneFailsToBind
// verifies that when a later listener in the configured list fails to
// bind, Start() closes every listener it had already opened instead of
// leaking their file descriptors/Serve goroutines. We occupy the named
// listener's port so its net.Listen call fails after the default listener
// has already been successfully bound, then assert the default listener's
// port is free again once Start returns its error.
func TestHTTPServer_Start_ClosesEarlierListenersWhenLaterOneFailsToBind(t *testing.T) {
	defaultPort := freePort(t)
	securePort := freePort(t)

	// Occupy the "secure" listener's port so the server's own bind attempt
	// for it fails with "address already in use". On every interface, as the
	// server binds it: on macOS a listener on 127.0.0.1 alone doesn't stop
	// another from binding the wildcard address.
	occupied, err := net.Listen("tcp", fmt.Sprintf(":%d", securePort))
	if err != nil {
		t.Fatalf("failed to occupy port: %v", err)
	}
	defer occupied.Close() //nolint:errcheck

	cfg := &config.HTTPConfig{
		Enabled: true,
		Port:    defaultPort,
		Listeners: []config.HTTPListener{
			{Name: "secure", Port: securePort},
		},
	}
	store := state.New()
	sc := scenarios.New(nil)
	log := logger.New(100)
	srv := httpserver.New(cfg, store, sc, log, nil)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(context.Background()) }()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected Start to fail because the named listener's port is occupied")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return within 5s after a listener bind failure")
	}

	// The default listener (bound successfully before the failure) must
	// have been closed too, not leaked: a fresh bind to the same port
	// should now succeed (on the wildcard address, as above).
	deadline := time.Now().Add(2 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", defaultPort))
		if err == nil {
			_ = ln.Close()
			return
		}
		lastErr = err
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("default listener's port never became free again (leaked): %v", lastErr)
}

// TestHTTPServer_LogAndStreamsKnowTheSource: a request matched by a pack's
// mock is logged with the pack as its source, and a stream it opens is
// registered under (pack, id): the management API addresses a mock by its
// id within its source, so a local mock and a pack's with the same id are
// told apart in the request log and when pushing to or closing streams.
func TestHTTPServer_LogAndStreamsKnowTheSource(t *testing.T) {
	const pack = "reg.example/acme/pay"
	stream := config.HTTPResponse{
		Status:  200,
		Headers: map[string]string{"Content-Type": "text/event-stream"},
		Stream:  &config.HTTPStream{KeepOpen: true, Events: []config.HTTPStreamEvent{{Data: "first"}}},
	}
	mocks := []config.HTTPMock{
		{ID: "x", Request: config.HTTPRequest{Method: "GET", Path: "/local"}, Response: config.HTTPResponse{Status: 200}},
		{ID: "x", Source: pack, Request: config.HTTPRequest{Method: "GET", Path: "/pack"}, Response: stream},
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	log := logger.New(100)
	srv := httpserver.New(&config.HTTPConfig{Enabled: true, Port: port, Mocks: mocks}, state.New(), scenarios.New(nil), log, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForHTTP(t, base, 2*time.Second)

	if resp, err := http.Get(base + "/local"); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close() //nolint:errcheck,gosec
	}
	resp, err := http.Get(base + "/pack")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if line, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil || line != "data: first\n" {
		t.Fatalf("first event = %q, %v", line, err)
	}

	if got := log.EntriesByMockID("http", "", "x"); len(got) != 1 || got[0].Path != "/local" {
		t.Errorf("the local mock's log entries = %+v", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(srv.ListStreams()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if info := srv.ListStreams(); len(info) != 1 || info[0].Source != pack || info[0].MockID != "x" {
		t.Fatalf("streams = %+v, want the pack's x", info)
	}
	if n, err := srv.PushStream("", "", "x", "to-local"); err == nil || n != 0 {
		t.Errorf("a push to the local mock x reached %d stream(s) (err %v): the pack's", n, err)
	}
	if n, err := srv.PushStream("", pack, "x", "to-pack"); err != nil || n != 1 {
		t.Errorf("a push to the pack's x: n=%d err=%v", n, err)
	}
	if n, err := srv.CloseStream("", pack, "x", ""); err != nil || n != 1 {
		t.Errorf("closing the pack's x: n=%d err=%v", n, err)
	}
	// The stream's own entry is logged when it ends.
	deadline = time.Now().Add(2 * time.Second)
	for len(log.EntriesByMockID("http", pack, "x")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := log.EntriesByMockID("http", pack, "x"); len(got) != 1 || got[0].Path != "/pack" || got[0].MatchedSource != pack {
		t.Errorf("the pack's mock's log entries = %+v", got)
	}
}
