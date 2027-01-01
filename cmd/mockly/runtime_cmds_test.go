package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/tlsutil"
)

// recordedRequest is one request the fake management API received.
type recordedRequest struct {
	method, path, body string
}

// fakeAPI is a stand-in for a running Mockly's management API that records
// every request and answers each with status and body.
type fakeAPI struct {
	mu       sync.Mutex
	requests []recordedRequest
	status   int
	body     string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, recordedRequest{r.Method, r.URL.EscapedPath(), string(data)})
	status, body := f.status, f.body
	f.mu.Unlock()
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (f *fakeAPI) reset(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests, f.status, f.body = nil, status, body
}

func (f *fakeAPI) recorded() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.requests...)
}

// serveFakeAPI serves api on a free local port, over TLS when tlsCfg is
// enabled (with the certificate Mockly itself would serve for it), and
// returns the port.
func serveFakeAPI(t *testing.T, api http.Handler, tlsCfg *config.TLSConfig) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if ln, err = tlsutil.WrapListener(ln, tlsCfg); err != nil {
		t.Fatal(err)
	}
	// The handshakes the TLS test fails on purpose are not worth a log line.
	srv := &http.Server{Handler: api, ErrorLog: log.New(io.Discard, "", 0)} //nolint:gosec // test server
	go srv.Serve(ln)                                                        //nolint:errcheck // ends with Close
	t.Cleanup(func() { _ = srv.Close() })
	return port
}

// plainAPIConfig writes a config whose management API is on port.
func plainAPIConfig(t *testing.T, port int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mockly.yaml")
	writeTestFile(t, path, fmt.Sprintf("mockly:\n  api:\n    port: %d\n", port))
	return path
}

// TestRuntimeCommandsSendTheRightRequests runs every runtime command against
// a fake management API and checks the request it sent, what it printed and
// its exit code.
func TestRuntimeCommandsSendTheRightRequests(t *testing.T) {
	api := &fakeAPI{}
	cfgPath := plainAPIConfig(t, serveFakeAPI(t, api, nil))
	dir := t.TempDir()
	page := filepath.Join(dir, "page.html")
	writeTestFile(t, page, "<h1>checkout</h1>")
	applyCfg := filepath.Join(dir, "apply.yaml")
	writeTestFile(t, applyCfg, strings.Replace(readFile(t, cfgPath), "mockly:", "protocols:\n  http:\n    enabled: true\n    mocks:\n      - id: applied\n        request: {method: GET, path: /applied}\n        response: {status: 200}\nmockly:", 1))

	for _, tc := range []struct {
		args               []string
		method, path, body string // body: a substring the request body must contain; "" means it must be empty
		stdout             string // a substring stdout must contain
	}{
		{[]string{"list"}, "GET", "/api/mocks/http", "", `{"answer":true}`},
		{[]string{"add", "http", "--id", "m1", "--method", "POST", "--path", "/orders", "--status", "201", "--body", "made", "--delay", "10ms"}, "POST", "/api/mocks/http", `"id":"m1"`, "Mock added."},
		{[]string{"add", "page", "--id", "p1", "--path", "/checkout", "--file", page}, "POST", "/api/mocks/http", `"id":"p1"`, "Page mock added."},
		{[]string{"delete", "m1"}, "DELETE", "/api/mocks/http/m1", "", "Deleted mock m1."},
		{[]string{"delete", "--protocol", "grpc", "a/b c"}, "DELETE", "/api/mocks/grpc/a%2Fb%20c", "", "Deleted mock a/b c."},
		{[]string{"status"}, "GET", "/api/protocols", "", `{"answer":true}`},
		{[]string{"reset"}, "POST", "/api/reset", "", "State and logs reset."},
		{[]string{"fault", "set", "--status", "503", "--error-rate", "0.5"}, "POST", "/api/fault/http", `"status":503`, "HTTP fault injection enabled."},
		{[]string{"fault", "clear"}, "DELETE", "/api/fault", "", "cleared for all protocols"},
		{[]string{"fault", "status"}, "GET", "/api/fault", "", `{"answer":true}`},
		{[]string{"scenario", "list"}, "GET", "/api/scenarios", "", `{"answer":true}`},
		{[]string{"scenario", "active"}, "GET", "/api/scenarios/active", "", `{"answer":true}`},
		{[]string{"scenario", "activate", "slow"}, "POST", "/api/scenarios/slow/activate", "", `Scenario "slow" activated.`},
		{[]string{"scenario", "deactivate", "slow"}, "DELETE", "/api/scenarios/slow/activate", "", `Scenario "slow" deactivated.`},
		{[]string{"apply", "-f", applyCfg}, "POST", "/api/mocks/http", `"id":"applied"`, "Config applied."},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			api.reset(200, `{"answer":true}`)
			args := tc.args
			if args[0] != "apply" { // apply's -f/--config names its file
				args = append(args, "-c", cfgPath)
			}
			code, stdout, stderr := runCLI(t, args...)
			if code != 0 {
				t.Fatalf("exit %d, stderr %q", code, stderr)
			}
			reqs := api.recorded()
			if len(reqs) != 1 {
				t.Fatalf("requests = %+v, want exactly one", reqs)
			}
			got := reqs[0]
			if got.method != tc.method || got.path != tc.path {
				t.Fatalf("request = %s %s, want %s %s", got.method, got.path, tc.method, tc.path)
			}
			if tc.body == "" && got.body != "" {
				t.Fatalf("request body = %q, want none", got.body)
			}
			if !strings.Contains(got.body, tc.body) {
				t.Fatalf("request body = %q, want it to contain %q", got.body, tc.body)
			}
			if !strings.Contains(stdout, tc.stdout) {
				t.Fatalf("stdout = %q, want it to contain %q", stdout, tc.stdout)
			}
		})
	}
}

// TestRuntimeCommandsFailOnAnAPIError: a non-2xx answer is an error for
// every command — delete, reset and fault clear used to report success.
func TestRuntimeCommandsFailOnAnAPIError(t *testing.T) {
	api := &fakeAPI{}
	cfgPath := plainAPIConfig(t, serveFakeAPI(t, api, nil))
	commands := [][]string{
		{"list"}, {"add", "http"}, {"delete", "no-such-id"}, {"status"}, {"reset"},
		{"fault", "set", "--delay", "1s"}, {"fault", "clear"}, {"fault", "status"},
		{"scenario", "list"}, {"scenario", "active"},
	}
	for _, status := range []int{404, 500} {
		for _, args := range commands {
			api.reset(status, `{"error":"nope"}`+"\n")
			code, stdout, stderr := runCLI(t, append(args, "-c", cfgPath)...)
			want := fmt.Sprintf(`Error: API error %d: {"error":"nope"}`, status)
			if code != 1 || !strings.Contains(stderr, want) {
				t.Errorf("%v on a %d: exit %d, stderr %q, want exit 1 and %q", args, status, code, stderr, want)
			}
			if strings.Contains(stdout, "Deleted") || strings.Contains(stdout, "reset.") || strings.Contains(stdout, "cleared") || strings.Contains(stdout, "added") {
				t.Errorf("%v on a %d reported success: %q", args, status, stdout)
			}
		}
	}
}

// TestRuntimeCommandsReportABrokenConfig is the regression test for the
// runtime commands ignoring config.Load's error and dereferencing its nil
// config: a broken config is a clean error, not a panic.
func TestRuntimeCommandsReportABrokenConfig(t *testing.T) {
	broken := filepath.Join(t.TempDir(), "broken.yaml")
	writeTestFile(t, broken, "mockly: [this is not\n")
	for _, args := range [][]string{
		{"list"}, {"add", "http"}, {"add", "page", "--file", broken}, {"delete", "x"}, {"status"}, {"reset"},
		{"fault", "set"}, {"fault", "clear"}, {"fault", "status"},
		{"scenario", "list"}, {"scenario", "active"}, {"scenario", "activate", "x"}, {"scenario", "deactivate", "x"},
	} {
		code, _, stderr := runCLI(t, append(args, "-c", broken)...)
		if code != 1 || !strings.HasPrefix(stderr, "Error: ") || strings.Contains(stderr, "panic") {
			t.Errorf("%v with a broken config: exit %d, stderr %q, want exit 1 and one Error: line", args, code, stderr)
		}
	}
}

// TestRuntimeCommandsPrintALargeAnswerWhole is the regression test for
// printResponse reading the answer with one Body.Read into 1 MiB, which cut
// a large mock list or log short.
func TestRuntimeCommandsPrintALargeAnswerWhole(t *testing.T) {
	api := &fakeAPI{}
	cfgPath := plainAPIConfig(t, serveFakeAPI(t, api, nil))
	large := `["` + strings.Repeat("x", 3<<20) + `"]`
	api.reset(200, large)
	code, stdout, stderr := runCLI(t, "list", "-c", cfgPath)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if strings.TrimSuffix(stdout, "\n") != large {
		t.Fatalf("printed %d bytes, want the whole %d-byte answer", len(stdout), len(large))
	}
}

// TestRuntimeCommandsUseTLSWhenTheAPIDoes: with mockly.api.tls enabled the
// commands speak https and trust the certificate at cert_file (here the
// self-signed one Mockly generates and writes there); without a cert_file
// to trust, verification fails with a pointer at --insecure, which works.
func TestRuntimeCommandsUseTLSWhenTheAPIDoes(t *testing.T) {
	dir := t.TempDir()
	api := &fakeAPI{}
	api.reset(200, `{"tls":true}`)
	tlsCfg := &config.TLSConfig{Enabled: true, CertFile: filepath.Join(dir, "api.crt"), KeyFile: filepath.Join(dir, "api.key")}
	port := serveFakeAPI(t, api, tlsCfg)

	withCert := filepath.Join(dir, "with-cert.yaml")
	writeTestFile(t, withCert, fmt.Sprintf("mockly:\n  api:\n    port: %d\n    tls:\n      enabled: true\n      cert_file: %s\n      key_file: %s\n", port, tlsCfg.CertFile, tlsCfg.KeyFile))
	if code, stdout, stderr := runCLI(t, "status", "-c", withCert); code != 0 || !strings.Contains(stdout, `{"tls":true}`) {
		t.Fatalf("status over TLS trusting cert_file: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if code, _, stderr := runCLI(t, "reset", "-c", withCert); code != 0 {
		t.Fatalf("reset over TLS: exit %d, stderr %q", code, stderr)
	}

	// An in-memory certificate (no cert_file) can't be verified.
	noCert := filepath.Join(dir, "no-cert.yaml")
	writeTestFile(t, noCert, fmt.Sprintf("mockly:\n  api:\n    port: %d\n    tls: {enabled: true}\n", port))
	if code, _, stderr := runCLI(t, "status", "-c", noCert); code != 1 || !strings.Contains(stderr, "--insecure") {
		t.Fatalf("status without a certificate to trust: exit %d, stderr %q, want a pointer at --insecure", code, stderr)
	}
	for _, args := range [][]string{{"status", "--insecure"}, {"fault", "status", "--insecure"}, {"scenario", "list", "--insecure"}} {
		if code, stdout, stderr := runCLI(t, append(args, "-c", noCert)...); code != 0 || !strings.Contains(stdout, `{"tls":true}`) {
			t.Fatalf("%v: exit %d, stdout %q, stderr %q", args, code, stdout, stderr)
		}
	}

	// Plain http against the TLS API is what the commands used to do.
	if code, _, _ := runCLI(t, "status", "-c", plainAPIConfig(t, port)); code != 1 {
		t.Fatalf("plain http against a TLS API: exit %d, want 1", code)
	}
}

// scenario activate and deactivate fail on a 404 and a 500 too, naming the
// scenario and carrying the API's message.
func TestScenarioActivationFailsOnAnAPIError(t *testing.T) {
	api := &fakeAPI{}
	cfgPath := plainAPIConfig(t, serveFakeAPI(t, api, nil))
	for _, status := range []int{404, 500} {
		for _, verb := range []string{"activate", "deactivate"} {
			api.reset(status, `{"error":"boom"}`)
			code, stdout, stderr := runCLI(t, "scenario", verb, "slow", "-c", cfgPath)
			if code != 1 || !strings.Contains(stderr, `Error: scenario "slow"`) || !strings.Contains(stderr, "boom") || strings.Contains(stdout, "activated") {
				t.Errorf("scenario %s on a %d: exit %d, stdout %q, stderr %q", verb, status, code, stdout, stderr)
			}
		}
	}
}

// apply sends every mock even after one fails, reports each failure, and
// exits 1 — it used to warn and exit 0.
func TestApplyFailsWhenAMockIsRejected(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	port := serveFakeAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		sent = append(sent, string(data))
		mu.Unlock()
		if strings.Contains(string(data), `"id":"bad`) {
			http.Error(w, "rejected", http.StatusBadRequest)
		}
	}), nil)
	applyCfg := filepath.Join(t.TempDir(), "apply.yaml")
	writeTestFile(t, applyCfg, fmt.Sprintf(`mockly:
  api: {port: %d}
protocols:
  http:
    enabled: true
    mocks:
      - {id: bad1, request: {method: GET, path: /a}, response: {status: 200}}
      - {id: good, request: {method: GET, path: /b}, response: {status: 200}}
      - {id: bad2, request: {method: GET, path: /c}, response: {status: 200}}
`, port))
	code, stdout, stderr := runCLI(t, "apply", "-f", applyCfg)
	if code != 1 || strings.Contains(stdout, "Config applied.") {
		t.Fatalf("exit %d, stdout %q, want exit 1 and no success message", code, stdout)
	}
	for _, want := range []string{`error: mock "bad1": API error 400: rejected`, `error: mock "bad2": API error 400: rejected`, "Error: 2 of 3 mock(s) could not be applied"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want %q", stderr, want)
		}
	}
	if len(sent) != 3 {
		t.Errorf("sent %d mocks, want all 3", len(sent))
	}
}

// An answer larger than the limit is an error, not a truncated print.
func TestRuntimeCommandsRejectAnOversizedAnswer(t *testing.T) {
	old := maxAPIResponse
	maxAPIResponse = 1 << 20
	t.Cleanup(func() { maxAPIResponse = old })
	api := &fakeAPI{}
	cfgPath := plainAPIConfig(t, serveFakeAPI(t, api, nil))

	api.reset(200, strings.Repeat("x", 1<<20))
	if code, stdout, stderr := runCLI(t, "list", "-c", cfgPath); code != 0 || len(stdout) != 1<<20+1 {
		t.Fatalf("an answer of exactly the limit: exit %d, %d bytes printed, stderr %q", code, len(stdout), stderr)
	}
	api.reset(200, strings.Repeat("x", 1<<20+1))
	code, stdout, stderr := runCLI(t, "list", "-c", cfgPath)
	if code != 1 || stdout != "" || !strings.Contains(stderr, "larger than 1 MiB") {
		t.Fatalf("an answer over the limit: exit %d, %d bytes printed, stderr %q", code, len(stdout), stderr)
	}
}

// How the API's certificate is trusted when cert_file is not the certificate
// the API serves: a file that is not PEM is an error of its own, and a
// cert_file not written yet leaves only the system roots, which a
// self-signed certificate fails (with a pointer at --insecure).
func TestRuntimeCommandsCertFileEdgeCases(t *testing.T) {
	dir := t.TempDir()
	api := &fakeAPI{}
	api.reset(200, `{}`)
	port := serveFakeAPI(t, api, &config.TLSConfig{Enabled: true, CertFile: filepath.Join(dir, "served.crt"), KeyFile: filepath.Join(dir, "served.key")})
	withCertFile := func(certFile string) string {
		path := filepath.Join(t.TempDir(), "mockly.yaml")
		writeTestFile(t, path, fmt.Sprintf("mockly:\n  api:\n    port: %d\n    tls:\n      enabled: true\n      cert_file: %s\n      key_file: %s\n", port, certFile, filepath.Join(dir, "unused.key")))
		return path
	}

	notPEM := filepath.Join(dir, "not-pem.crt")
	writeTestFile(t, notPEM, "this is not a certificate\n")
	code, _, stderr := runCLI(t, "status", "-c", withCertFile(notPEM))
	if code != 1 || !strings.Contains(stderr, "holds no PEM certificate") {
		t.Fatalf("a cert_file that isn't PEM: exit %d, stderr %q", code, stderr)
	}

	code, _, stderr = runCLI(t, "status", "-c", withCertFile(filepath.Join(dir, "not-written-yet.crt")))
	if code != 1 || !strings.Contains(stderr, "could not verify the Mockly API's TLS certificate") || !strings.Contains(stderr, "--insecure") || strings.Contains(stderr, "reading") {
		t.Fatalf("a cert_file not written yet: exit %d, stderr %q, want a verification failure against the system roots", code, stderr)
	}
	if n := len(api.recorded()); n != 0 {
		t.Fatalf("the API answered %d request(s) it should never have been sent", n)
	}
}
