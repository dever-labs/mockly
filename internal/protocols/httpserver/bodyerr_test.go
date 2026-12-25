package httpserver_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/httpserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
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

// startServerWithErrLog starts a server whose error log goes to errLog.
func startServerWithErrLog(t *testing.T, mocks []config.HTTPMock, errLog io.Writer) string {
	t.Helper()
	return startServerWithScenarios(t, mocks, scenarios.New(nil), errLog)
}

func startServerWithScenarios(t *testing.T, mocks []config.HTTPMock, sc *scenarios.Store, errLog io.Writer) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	cfg := &config.HTTPConfig{Enabled: true, Port: port, Mocks: mocks}
	srv := httpserver.New(cfg, state.New(), sc, logger.New(100), nil)
	srv.SetErrorLog(errLog)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForHTTP(t, base, 2*time.Second)
	return base
}

// A body.file that can't be read at request time — a local mock's or a
// pack's, top-level or in a sequence — answers a 500 that names the mock
// but not the file's path on this host, and the path and cause go to the
// error log instead.
func TestHTTPServer_BodyFileReadFailure(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "secret-host-dir", "page.html")
	present := filepath.Join(dir, "ok.html")
	if err := os.WriteFile(present, []byte("<p>ok</p>"), 0o600); err != nil {
		t.Fatal(err)
	}

	mocks := []config.HTTPMock{
		{
			ID:       "local-page",
			Request:  config.HTTPRequest{Method: "GET", Path: "/local"},
			Response: config.HTTPResponse{Status: 200, Body: config.HTTPBody{File: missing}},
		},
		{
			ID:       "pack-page",
			Source:   "reg.example/team/pay",
			Request:  config.HTTPRequest{Method: "GET", Path: "/pack"},
			Response: config.HTTPResponse{Status: 200, Body: config.HTTPBody{File: missing}},
		},
		{
			ID:      "seq-page",
			Request: config.HTTPRequest{Method: "GET", Path: "/seq"},
			Sequence: []config.HTTPResponse{
				{Status: 200, Body: config.HTTPBody{File: missing}},
			},
		},
		{
			ID:       "fine-page",
			Request:  config.HTTPRequest{Method: "GET", Path: "/fine"},
			Response: config.HTTPResponse{Status: 200, Body: config.HTTPBody{File: present}},
		},
	}
	errLog := &syncBuffer{}
	base := startServerWithErrLog(t, mocks, errLog)

	get := func(path string) (int, string, string) {
		t.Helper()
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header.Get("Content-Type")
	}

	for _, tc := range []struct{ path, id, mention string }{
		{"/local", "local-page", `"local-page"`},
		{"/pack", "pack-page", `"pack-page" (pack reg.example/team/pay)`},
		{"/seq", "seq-page", `"seq-page"`},
	} {
		status, body, ct := get(tc.path)
		if status != http.StatusInternalServerError {
			t.Errorf("%s: status = %d, want 500 (body %q)", tc.path, status, body)
		}
		if strings.Contains(body, dir) || strings.Contains(body, "secret-host-dir") {
			t.Errorf("%s: the response leaks the host path: %q", tc.path, body)
		}
		if !strings.Contains(body, tc.id) {
			t.Errorf("%s: the response does not name the mock %q: %q", tc.path, tc.id, body)
		}
		if ct != "application/json" {
			t.Errorf("%s: Content-Type = %q, want application/json", tc.path, ct)
		}
		logged := errLog.String()
		if !strings.Contains(logged, "error: http mock "+tc.mention) || !strings.Contains(logged, missing) {
			t.Errorf("%s: the error log does not name the mock and the full path:\n%s", tc.path, logged)
		}
	}

	if status, body, _ := get("/fine"); status != 200 || body != "<p>ok</p>" {
		t.Errorf("/fine: got %d %q, want 200 <p>ok</p>", status, body)
	}
}

// TestHTTPServer_UnreadableBodyThatIsNotSentIsNoError: a mock whose own
// body file can't be read answers as configured whenever that body is not
// what it sends — a sequence entry with a body of its own, an exhausted
// sequence's 404, a scenario patch that replaces the body or disables the
// mock — and with the 500 only when it is (a patch of the status alone).
func TestHTTPServer_UnreadableBodyThatIsNotSentIsNoError(t *testing.T) {
	gone := config.HTTPBody{File: filepath.Join(t.TempDir(), "gone.json")}
	mocks := []config.HTTPMock{
		{
			ID:                "seq",
			Request:           config.HTTPRequest{Method: "GET", Path: "/seq"},
			Response:          config.HTTPResponse{Status: 200, Body: gone},
			Sequence:          []config.HTTPResponse{{Status: 201, Body: config.NewHTTPBodyLiteral("first")}},
			SequenceExhausted: config.SequenceExhaustedNotFound,
		},
		{ID: "patched-body", Request: config.HTTPRequest{Method: "GET", Path: "/patched-body"}, Response: config.HTTPResponse{Status: 200, Body: gone}},
		{ID: "patched-off", Request: config.HTTPRequest{Method: "GET", Path: "/patched-off"}, Response: config.HTTPResponse{Status: 200, Body: gone}},
		{ID: "patched-status", Request: config.HTTPRequest{Method: "GET", Path: "/patched-status"}, Response: config.HTTPResponse{Status: 200, Body: gone}},
	}
	sc := scenarios.New([]config.Scenario{{ID: "s", Patches: []config.MockPatch{
		{MockID: "patched-body", Body: `{"down":true}`},
		{MockID: "patched-off", Disabled: true},
		{MockID: "patched-status", Status: 503},
	}}})
	sc.Activate("s")
	errLog := &syncBuffer{}
	base := startServerWithScenarios(t, mocks, sc, errLog)
	for _, tc := range []struct {
		path   string
		status int
		body   string
	}{
		{"/seq", 201, "first"},
		{"/seq", 404, "sequence exhausted"},
		{"/seq", 404, "sequence exhausted"},
		{"/patched-body", 200, `{"down":true}`},
		{"/patched-off", 404, "disabled by active scenario"},
		{"/patched-status", 500, `could not be read`},
	} {
		resp, err := http.Get(base + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status || !strings.Contains(string(b), tc.body) {
			t.Errorf("%s: %d %q, want %d with %q", tc.path, resp.StatusCode, b, tc.status, tc.body)
		}
	}
	logged := errLog.String()
	if strings.Contains(logged, `"seq"`) || strings.Contains(logged, "patched-body") || strings.Contains(logged, "patched-off") {
		t.Errorf("a body that was not sent was logged as unreadable:\n%s", logged)
	}
	if !strings.Contains(logged, "patched-status") {
		t.Errorf("the unreadable body that was sent is not logged:\n%s", logged)
	}
}
