package main

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

const (
	testPublishToken = "publish-secret"
	testReadToken    = "read-secret"
)

// authRegistry starts a real registry on loopback with two tokens and points
// the session store at a fresh file. It returns the registry's host and the
// session store path.
func authRegistry(t *testing.T) (host, sessions string) {
	t.Helper()
	t.Setenv("TEST_PUBLISH_TOKEN", testPublishToken)
	t.Setenv("TEST_READ_TOKEN", testReadToken)
	srv, err := registry.New(registry.Config{
		Storage: t.TempDir(),
		Tokens: []registry.TokenConfig{
			{Name: "publisher", Env: "TEST_PUBLISH_TOKEN", Publish: []string{"team", "acme-*"}},
			{Name: "reader", Env: "TEST_READ_TOKEN"},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	sessions = filepath.Join(t.TempDir(), "sessions.json")
	t.Setenv("MOCKLY_SESSIONS_FILE", sessions)
	return strings.TrimPrefix(ts.URL, "http://"), sessions
}

// runCmd executes a command with args and stdin, returning what it printed.
func runCmd(t *testing.T, cmd *cobra.Command, stdin string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd.SetArgs(args)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.Execute()
	return out.String(), err
}

func auth(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	return runCmd(t, authCmd(), stdin, args...)
}

// captureWarnings collects session-store warnings instead of printing them.
func captureWarnings(t *testing.T) *[]string {
	t.Helper()
	var mu sync.Mutex
	var got []string
	prev := pack.SessionWarning
	pack.SessionWarning = func(msg string) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, msg)
	}
	t.Cleanup(func() { pack.SessionWarning = prev })
	return &got
}

func storedSession(t *testing.T, host string) *pack.Session {
	t.Helper()
	s, err := pack.LoadSessions()
	if err != nil {
		t.Fatal(err)
	}
	return s.Get(host)
}

func TestAuthLoginLogout(t *testing.T) {
	host, sessions := authRegistry(t)

	// --token-stdin: checked against the registry, then stored owner-only.
	out, err := auth(t, testPublishToken+"\n", "login", host, "--token-stdin")
	if err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Logged in to "+host+" as publisher") || !strings.Contains(out, "team, acme-*") {
		t.Errorf("login output:\n%s", out)
	}
	if sess := storedSession(t, host); sess == nil || sess.Token != testPublishToken || sess.CredentialHelper != "" {
		t.Fatalf("stored session = %+v", sess)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(sessions); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("session store mode = %v (%v), want 0600", fi.Mode().Perm(), err)
		}
	}
	if strings.Contains(out, testPublishToken) {
		t.Error("login printed the token")
	}

	// --token replaces it.
	if out, err := auth(t, "", "login", host, "--token", testReadToken); err != nil || !strings.Contains(out, "as reader") {
		t.Fatalf("login --token: %v\n%s", err, out)
	}
	if sess := storedSession(t, host); sess.Token != testReadToken {
		t.Fatalf("second login didn't replace the session: %+v", sess)
	}

	// Exactly one credential source; and only things that are a host.
	for _, args := range [][]string{
		{"login", host},
		{"login", host, "--token", "a", "--token-stdin"},
		{"login", "https://" + host, "--token", "a"},
		{"login", host + "/team", "--token", "a"},
		{"login", "bad host", "--token", "a"},
		{"login", "", "--token", "a"},
		{"logout", "https://" + host},
		{"logout", "../etc"},
	} {
		if out, err := auth(t, "", args...); err == nil {
			t.Errorf("auth %v: accepted\n%s", args, out)
		}
	}
	if out, err := auth(t, "\n", "login", host, "--token-stdin"); err == nil || !strings.Contains(err.Error(), "no token on stdin") {
		t.Errorf("empty stdin: %v\n%s", err, out)
	}

	// Logout removes it; a second logout says so.
	if out, err := auth(t, "", "logout", host); err != nil || !strings.Contains(out, "Logged out of "+host) {
		t.Fatalf("logout: %v\n%s", err, out)
	}
	if storedSession(t, host) != nil {
		t.Fatal("session still stored after logout")
	}
	if _, err := auth(t, "", "logout", host); err == nil || !strings.Contains(err.Error(), "not logged in to "+host) {
		t.Fatalf("second logout: %v", err)
	}
}

// TestAuthLoginRejectedToken is the regression test for a bad token at login
// being answered with the generic 401 hint — "run `mockly auth login <host>`",
// the very command that just failed.
func TestAuthLoginRejectedToken(t *testing.T) {
	host, _ := authRegistry(t)
	out, err := auth(t, "wrong-token\n", "login", host, "--token-stdin")
	if err == nil {
		t.Fatalf("a wrong token logged in:\n%s", out)
	}
	msg := err.Error()
	if !strings.Contains(msg, "token rejected by "+host) {
		t.Errorf("err = %q, want \"token rejected by %s\"", msg, host)
	}
	if strings.Contains(msg, "mockly auth login") || strings.Contains(msg, "wrong-token") {
		t.Errorf("err = %q tells the user to log in (or echoes the token)", msg)
	}
	if storedSession(t, host) != nil {
		t.Error("a rejected token was stored")
	}
}

func TestAuthHostsAreNormalised(t *testing.T) {
	for in, want := range map[string]string{
		"Registry.Acme.Internal":       "registry.acme.internal",
		"registry.acme.internal.":      "registry.acme.internal",
		"REGISTRY.ACME.INTERNAL.:5000": "registry.acme.internal:5000",
		"localhost:5000":               "localhost:5000",
	} {
		if got, err := registryHostArg(in); err != nil || got != want {
			t.Errorf("registryHostArg(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "https://registry.acme.internal", "registry.acme.internal/team", "a b", "..", "host:port", "user@host"} {
		if got, err := registryHostArg(bad); err == nil {
			t.Errorf("registryHostArg(%q) = %q, want an error", bad, got)
		}
	}

	// A session stored under one spelling is removed under another.
	t.Setenv("MOCKLY_SESSIONS_FILE", filepath.Join(t.TempDir(), "sessions.json"))
	if err := pack.UpdateSessions(func(s *pack.Sessions) error {
		s.Set("registry.acme.internal", &pack.Session{Token: "t"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if out, err := auth(t, "", "logout", "Registry.Acme.Internal."); err != nil {
		t.Fatalf("logout under another spelling: %v\n%s", err, out)
	}
	if storedSession(t, "registry.acme.internal") != nil {
		t.Fatal("session not removed")
	}
}

// TestAuthRecoversFromACorruptStore is the regression test for a malformed
// sessions.json making `auth login` and `auth logout` fail — the only
// commands that could have fixed it.
func TestAuthRecoversFromACorruptStore(t *testing.T) {
	host, sessions := authRegistry(t)
	warnings := captureWarnings(t)
	corrupt := func() {
		t.Helper()
		if err := os.WriteFile(sessions, []byte("{definitely not json"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	corrupt()
	if out, err := auth(t, "", "status"); err == nil || !strings.Contains(err.Error(), sessions) {
		t.Errorf("status with a corrupt store: err = %v, want one naming %s\n%s", err, sessions, out)
	}

	if out, err := auth(t, "", "logout", host); err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("logout with a corrupt store: %v\n%s", err, out)
	}
	if s, err := pack.LoadSessions(); err != nil || len(s.Sessions) != 0 {
		t.Fatalf("logout didn't replace the corrupt store: %+v, %v", s, err)
	}

	corrupt()
	if out, err := auth(t, testReadToken, "login", host, "--token-stdin"); err != nil {
		t.Fatalf("login with a corrupt store: %v\n%s", err, out)
	}
	if sess := storedSession(t, host); sess == nil || sess.Token != testReadToken {
		t.Fatalf("session after login over a corrupt store = %+v", sess)
	}
	if len(*warnings) < 2 || !strings.Contains((*warnings)[0], sessions) {
		t.Errorf("warnings = %q, want one per replaced store, naming the file", *warnings)
	}
}

// TestAuthStatus covers the exit status (non-zero when a stored credential
// fails its check — it used to be 0) and which credential is reported as
// checked when the env var overrides the session.
func TestAuthStatus(t *testing.T) {
	host, _ := authRegistry(t)

	if out, err := auth(t, "", "status"); err != nil || !strings.Contains(out, "Not logged in to any registry") {
		t.Fatalf("status with nothing stored: %v\n%s", err, out)
	}

	if _, err := auth(t, testPublishToken, "login", host, "--token-stdin"); err != nil {
		t.Fatal(err)
	}
	out, err := auth(t, "", "status")
	if err != nil || !strings.Contains(out, host) || !strings.Contains(out, "✓ stored token is valid, as publisher") {
		t.Fatalf("status with a valid session: %v\n%s", err, out)
	}

	// The registry stops accepting the stored token.
	if err := pack.UpdateSessions(func(s *pack.Sessions) error {
		s.Get(host).Token = "revoked-token"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	out, err = auth(t, "", "status")
	if err == nil {
		t.Fatalf("status exits 0 with a rejected stored token:\n%s", out)
	}
	if !strings.Contains(out, "✗ stored token rejected by "+host) || strings.Contains(out, "revoked-token") {
		t.Errorf("status output for a rejected token:\n%s", out)
	}
	// --offline lists without checking, so it can't fail on that account.
	if out, err := auth(t, "", "status", "--offline"); err != nil || !strings.Contains(out, host) || strings.Contains(out, "✗") {
		t.Fatalf("status --offline: %v\n%s", err, out)
	}

	// The env var overrides the session: it is what gets checked, and the
	// output says so rather than vouching for the stored token.
	envVar := pack.TokenEnvVar(host)
	t.Setenv(envVar, testReadToken)
	out, err = auth(t, "", "status")
	if err != nil {
		t.Fatalf("status with a valid env token over a rejected session: %v\n%s", err, out)
	}
	if !strings.Contains(out, "overridden by "+envVar) || !strings.Contains(out, "✓ "+envVar+" is valid, as reader") {
		t.Errorf("status doesn't say the env var was the credential checked:\n%s", out)
	}
	if strings.Contains(out, "stored token is valid") {
		t.Errorf("status vouches for the stored token it didn't check:\n%s", out)
	}
	t.Setenv(envVar, "bad-env-token")
	out, err = auth(t, "", "status")
	if err == nil || !strings.Contains(out, "✗ "+envVar+" rejected by "+host) {
		t.Fatalf("status with a rejected env token: %v\n%s", err, out)
	}

	// Login and logout mention an env var that will keep winning.
	t.Setenv(envVar, testReadToken)
	if out, err := auth(t, testPublishToken, "login", host, "--token-stdin"); err != nil || !strings.Contains(out, envVar+" is set and takes precedence") {
		t.Errorf("login with the env var set: %v\n%s", err, out)
	}
	if out, err := auth(t, "", "logout", host); err != nil || !strings.Contains(out, envVar+" is still set") {
		t.Errorf("logout with the env var set: %v\n%s", err, out)
	}
}

// TestAuthLoginStoresAnAbsoluteHelperPath is the regression test for
// `--credential-helper ./helper.sh` being stored verbatim and then failing
// from every other directory.
func TestAuthLoginStoresAnAbsoluteHelperPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script helper")
	}
	host, _ := authRegistry(t)
	dir := t.TempDir()
	// Resolve symlinks (macOS /var -> /private/var) so paths compare equal.
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(dir, "helper.sh")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nread host\necho "+testPublishToken+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Chdir(dir)
	out, err := auth(t, "", "login", host, "--credential-helper", "./helper.sh")
	if err != nil || !strings.Contains(out, "as publisher") {
		t.Fatalf("login with a relative helper: %v\n%s", err, out)
	}
	sess := storedSession(t, host)
	if sess == nil || sess.CredentialHelper != helper || sess.Token != "" {
		t.Fatalf("stored session = %+v, want credential_helper %s", sess, helper)
	}

	// From anywhere else, the session still resolves.
	t.Chdir(t.TempDir())
	if tok, err := pack.ResolveToken(context.Background(), host); err != nil || tok != testPublishToken {
		t.Fatalf("resolving from another directory: %q, %v", tok, err)
	}
	if out, err := auth(t, "", "status"); err != nil || !strings.Contains(out, "credential helper "+helper) || !strings.Contains(out, "is valid, as publisher") {
		t.Fatalf("status with a helper: %v\n%s", err, out)
	}

	// A bare name is found on PATH, and stored absolute too.
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := auth(t, "", "login", host, "--credential-helper", "helper.sh"); err != nil {
		t.Fatalf("login with a helper on PATH: %v\n%s", err, out)
	}
	if sess := storedSession(t, host); sess.CredentialHelper != helper {
		t.Fatalf("helper found on PATH stored as %q, want %s", sess.CredentialHelper, helper)
	}

	// A helper that doesn't exist, or whose token is refused, isn't stored.
	if _, err := auth(t, "", "logout", host); err != nil {
		t.Fatal(err)
	}
	if _, err := auth(t, "", "login", host, "--credential-helper", "./no-such-helper"); err == nil {
		t.Error("a missing helper was accepted")
	}
	bad := filepath.Join(dir, "bad.sh")
	if err := os.WriteFile(bad, []byte("#!/bin/sh\necho not-a-valid-token\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := auth(t, "", "login", host, "--credential-helper", bad); err == nil || !strings.Contains(err.Error(), "token from credential helper "+bad+" rejected by "+host) {
		t.Errorf("helper returning a bad token: err = %v", err)
	}
	if storedSession(t, host) != nil {
		t.Error("a failed helper login stored a session")
	}
}
