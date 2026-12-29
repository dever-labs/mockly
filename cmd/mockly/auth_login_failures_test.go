package main

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// staticHost is a registry without /v1/auth/whoami — a static file host,
// answering every path with status — and its session store.
func staticHost(t *testing.T, status int) (host, sessions string) {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte("nope")) //nolint:errcheck,gosec // test server
	}))
	t.Cleanup(ts.Close)
	sessions = filepath.Join(t.TempDir(), "sessions.json")
	t.Setenv("MOCKLY_SESSIONS_FILE", sessions)
	return strings.TrimPrefix(ts.URL, "http://"), sessions
}

// TestAuthLoginToARegistryThatCantVerify: a registry with no whoami (404 or
// 405) gets the credential stored unchecked, and says so.
func TestAuthLoginToARegistryThatCantVerify(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		host, _ := staticHost(t, status)
		out, err := auth(t, "tok\n", "login", host, "--token-stdin")
		if err != nil {
			t.Fatalf("%d: login: %v\n%s", status, err, out)
		}
		if !strings.Contains(out, "Note: "+host+" can't verify tokens; storing it unchecked.") ||
			!strings.Contains(out, "Stored credential for "+host) || strings.Contains(out, "Logged in") {
			t.Errorf("%d: login output:\n%s", status, out)
		}
		if sess := storedSession(t, host); sess == nil || sess.Token != "tok" {
			t.Errorf("%d: stored session = %+v, want the unchecked token", status, sess)
		}
	}
}

// TestAuthLoginRegistryErrorStoresNothing: any other failure to check the
// token — a server error, or no registry there at all — is "not logged in",
// and stores nothing.
func TestAuthLoginRegistryErrorStoresNothing(t *testing.T) {
	host, sessions := staticHost(t, http.StatusInternalServerError)
	out, err := auth(t, "", "login", host, "--token", "tok")
	if err == nil || !strings.HasPrefix(err.Error(), "not logged in: ") || !strings.Contains(err.Error(), "500") {
		t.Fatalf("500 from whoami: err = %v\n%s", err, out)
	}
	if _, statErr := os.Stat(sessions); !os.IsNotExist(statErr) {
		t.Errorf("a failed login wrote %s (%v)", sessions, statErr)
	}

	// Nothing listening: a network error.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	l.Close() //nolint:errcheck,gosec // only its address is wanted
	out, err = auth(t, "", "login", closed, "--token", "tok")
	if err == nil || !strings.HasPrefix(err.Error(), "not logged in: ") || strings.Contains(err.Error(), "rejected") {
		t.Fatalf("unreachable registry: err = %v\n%s", err, out)
	}
	if storedSession(t, closed) != nil {
		t.Error("a login to an unreachable registry stored a session")
	}
}

// TestAuthLoginFailingHelperLeavesSessionsAlone: a credential helper that
// fails is an error before anything is checked or stored, and the session
// already stored for the host stays exactly as it was.
func TestAuthLoginFailingHelperLeavesSessionsAlone(t *testing.T) {
	host, sessions := authRegistry(t)
	if out, err := auth(t, "", "login", host, "--token", testPublishToken); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	before, err := os.ReadFile(sessions)
	if err != nil {
		t.Fatal(err)
	}

	// The test binary as the helper: run as the CLI, "get" is an unknown
	// command, so it exits non-zero — on every OS, with no script.
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(runCLIEnv, "1")
	out, err := auth(t, "", "login", host, "--credential-helper", helper)
	if err == nil || !strings.Contains(err.Error(), "credential helper") || !strings.Contains(err.Error(), "failed") {
		t.Fatalf("failing helper: err = %v\n%s", err, out)
	}
	after, err := os.ReadFile(sessions)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("a failed helper login changed %s:\nbefore %s\nafter  %s", sessions, before, after)
	}
	if sess := storedSession(t, host); sess == nil || sess.Token != testPublishToken || sess.CredentialHelper != "" {
		t.Fatalf("stored session = %+v, want the earlier token", sess)
	}
}
