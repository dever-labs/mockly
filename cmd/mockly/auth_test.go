package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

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

	backups := func() []string {
		t.Helper()
		found, _ := filepath.Glob(sessions + ".corrupt-*")
		return found
	}

	corrupt()
	if out, err := auth(t, "", "status"); err == nil || !strings.Contains(err.Error(), sessions) {
		t.Errorf("status with a corrupt store: err = %v, want one naming %s\n%s", err, sessions, out)
	}
	if len(backups()) != 0 || readFile(t, sessions) != "{definitely not json" {
		t.Fatal("`auth status` changed a store it could not read")
	}

	if out, err := auth(t, "", "logout", host); err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("logout with a corrupt store: %v\n%s", err, out)
	}
	if s, err := pack.LoadSessions(); err != nil || len(s.Sessions) != 0 {
		t.Fatalf("logout didn't replace the corrupt store: %+v, %v", s, err)
	}
	// What was there is kept, as it was, next to the store.
	if got := backups(); len(got) != 1 || readFile(t, got[0]) != "{definitely not json" {
		t.Fatalf("copies of the corrupt store: %v, want one holding its bytes", got)
	}

	corrupt()
	if out, err := auth(t, testReadToken, "login", host, "--token-stdin"); err != nil {
		t.Fatalf("login with a corrupt store: %v\n%s", err, out)
	}
	if sess := storedSession(t, host); sess == nil || sess.Token != testReadToken {
		t.Fatalf("session after login over a corrupt store = %+v", sess)
	}
	if len(*warnings) < 2 || !strings.Contains((*warnings)[0], sessions) || !strings.Contains((*warnings)[0], backups()[0]) {
		t.Errorf("warnings = %q, want one per replaced store, naming the file and its copy", *warnings)
	}
}

// TestAuthLeavesANewerStoreAlone is the regression test for `auth login`
// and `auth logout` rewriting a sessions.json of a version they don't know
// in their own format — dropping every other host's credential, and
// whatever else the newer format keeps, with no copy.
func TestAuthLeavesANewerStoreAlone(t *testing.T) {
	host, sessions := authRegistry(t)
	const newer = `{"version": 7, "sessions": {"other.example": {"token": "someone-elses", "expires": "2099-01-01"}}}`
	writeTestFile(t, sessions, newer)
	for name, run := range map[string]func() (string, error){
		"login":  func() (string, error) { return auth(t, testReadToken, "login", host, "--token-stdin") },
		"logout": func() (string, error) { return auth(t, "", "logout", "other.example") },
		"status": func() (string, error) { return auth(t, "", "status") },
	} {
		out, err := run()
		if err == nil || !strings.Contains(err.Error(), "version 7") || !strings.Contains(err.Error(), "upgrade mockly") {
			t.Errorf("auth %s with a version-7 store: err = %v, want it refused with what to do\n%s", name, err, out)
		}
		if got := readFile(t, sessions); got != newer {
			t.Fatalf("auth %s modified a store of a version it doesn't know:\n%s", name, got)
		}
	}
	if found, _ := filepath.Glob(sessions + ".corrupt-*"); len(found) != 0 {
		t.Errorf("a well-formed store was treated as corrupt: %v", found)
	}
}

// TestAuthThroughASymlinkedStore is the regression test for a symlinked
// sessions.json being replaced by a regular file, after which `auth logout`
// reported a credential removed that was still in the real store.
func TestAuthThroughASymlinkedStore(t *testing.T) {
	host, sessions := authRegistry(t)
	real := filepath.Join(t.TempDir(), "synced", "sessions.json")
	if err := os.MkdirAll(filepath.Dir(real), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, sessions); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if out, err := auth(t, testPublishToken, "login", host, "--token-stdin"); err != nil {
		t.Fatalf("login: %v\n%s", err, out)
	}
	if !strings.Contains(readFile(t, real), testPublishToken) {
		t.Fatalf("the token is not in the real store:\n%s", readFile(t, real))
	}
	if out, err := auth(t, "", "logout", host); err != nil || !strings.Contains(out, "Logged out of "+host) {
		t.Fatalf("logout: %v\n%s", err, out)
	}
	if strings.Contains(readFile(t, real), testPublishToken) {
		t.Fatalf("`auth logout` reported success, and the real store still holds the token:\n%s", readFile(t, real))
	}
	if fi, err := os.Lstat(sessions); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("sessions.json is no longer a symlink: %v, %v", fi, err)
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

// exitCode is the exit status run() would give err.
func exitCode(err error) int {
	var coded *exitCodeError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &coded):
		return coded.code
	}
	return 1
}

// TestAuthStatusChecksTokensFromTheEnvironment is the regression test for
// `auth status` exiting 0 with a rejected token in
// MOCKLY_REGISTRY_TOKEN_<HOST> — the credential a CI job actually uses —
// because only hosts with a stored session were looked at.
func TestAuthStatusChecksTokensFromTheEnvironment(t *testing.T) {
	host, _ := authRegistry(t)
	envVar := pack.TokenEnvVar(host)

	t.Setenv(envVar, "a-token-the-registry-does-not-know")
	out, err := auth(t, "", "status")
	if exitCode(err) != exitAuthRejected {
		t.Fatalf("status with a rejected env-only token: exit %d (%v), want %d\n%s", exitCode(err), err, exitAuthRejected, out)
	}
	if !strings.Contains(out, host) || !strings.Contains(out, "✗ "+envVar+" rejected by "+host) || strings.Contains(out, "Not logged in") {
		t.Errorf("status output for a rejected env-only token:\n%s", out)
	}
	if strings.Contains(out, "a-token-the-registry-does-not-know") {
		t.Errorf("status printed the token:\n%s", out)
	}

	t.Setenv(envVar, testReadToken)
	out, err = auth(t, "", "status")
	if err != nil || !strings.Contains(out, "token from the environment ("+envVar+")") || !strings.Contains(out, "✓ "+envVar+" is valid, as reader") {
		t.Fatalf("status with a valid env-only token: %v\n%s", err, out)
	}
	if out, err := auth(t, "", "status", "--offline"); err != nil || !strings.Contains(out, host) || !strings.Contains(out, envVar) || strings.Contains(out, "✓") {
		t.Fatalf("status --offline with an env-only token: %v\n%s", err, out)
	}

	// A variable that is no host's variable is pointed out, not checked,
	// and not a failure.
	t.Setenv("MOCKLY_REGISTRY_TOKEN_PACKS-ACME", "x")
	t.Setenv("MOCKLY_REGISTRY_TOKEN_", "x")
	out, err = auth(t, "", "status")
	if err != nil || !strings.Contains(out, "MOCKLY_REGISTRY_TOKEN_PACKS-ACME is set but does not name a registry host") {
		t.Fatalf("status with a stray token variable: %v\n%s", err, out)
	}

	// A port written with one "_" decodes to something that looks like a
	// host ("127.0.0.1.5077") but is none: it is reported as a stray, with
	// the variable that was meant, not checked against an invented host.
	t.Setenv("MOCKLY_REGISTRY_TOKEN_127_0_0_1_5077", "x")
	t.Setenv("MOCKLY_REGISTRY_TOKEN_LOCALHOST_5000", "x")
	out, err = auth(t, "", "status", "--offline")
	if err != nil {
		t.Fatalf("status with a misnamed variable: %v\n%s", err, out)
	}
	for _, want := range []string{
		"MOCKLY_REGISTRY_TOKEN_127_0_0_1_5077 is set but does not name a registry host, so mockly ignores it; the variable for host 127.0.0.1:5077 is MOCKLY_REGISTRY_TOKEN_127_0_0_1___5077",
		"MOCKLY_REGISTRY_TOKEN_LOCALHOST_5000 is set but does not name a registry host, so mockly ignores it; the variable for host localhost:5000 is MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "127.0.0.1.5077") || strings.Contains(out, "localhost.5000") {
		t.Errorf("status reports a host no variable names:\n%s", out)
	}
}

// TestAuthStatusTellsRejectedFromUnchecked: a registry that could not be
// reached is not a registry that said no. The two are worded differently
// and exit differently (2, not 1), so a script can tell "the token is bad"
// from "nothing is known".
func TestAuthStatusTellsRejectedFromUnchecked(t *testing.T) {
	host, _ := authRegistry(t)
	// A host nothing listens on.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	ln.Close() //nolint:errcheck,gosec

	if err := pack.UpdateSessions(func(s *pack.Sessions) error {
		s.Set(dead, &pack.Session{Token: "whatever", CreatedAt: time.Now()})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	out, err := auth(t, "", "status")
	if exitCode(err) != exitAuthUnchecked {
		t.Fatalf("status with an unreachable registry: exit %d (%v), want %d\n%s", exitCode(err), err, exitAuthUnchecked, out)
	}
	if !strings.Contains(out, "? stored token could not be checked") || strings.Contains(out, "rejected") || strings.Contains(out, "✗") {
		t.Errorf("status output for an unreachable registry:\n%s", out)
	}
	if !strings.Contains(err.Error(), "could not be checked") || !strings.Contains(err.Error(), "none was rejected") {
		t.Errorf("err = %v", err)
	}

	// A valid credential next to it changes nothing about that.
	if _, err := auth(t, testReadToken, "login", host, "--token-stdin"); err != nil {
		t.Fatal(err)
	}
	if out, err := auth(t, "", "status"); exitCode(err) != exitAuthUnchecked || !strings.Contains(out, "✓ stored token is valid") {
		t.Fatalf("status with one valid and one unreachable: exit %d\n%s", exitCode(err), out)
	}
	// A rejected one does: that is the stronger statement.
	t.Setenv(pack.TokenEnvVar(host), "revoked")
	out, err = auth(t, "", "status")
	if exitCode(err) != exitAuthRejected || !strings.Contains(err.Error(), "rejected") || !strings.Contains(err.Error(), "could not be checked") {
		t.Fatalf("status with one rejected and one unreachable: exit %d (%v)\n%s", exitCode(err), err, out)
	}
	if exitAuthRejected == exitAuthUnchecked || exitAuthRejected == 0 || exitAuthUnchecked == 0 {
		t.Fatal("the two failures must have different, non-zero exit codes")
	}

	// A helper that fails is "could not be checked" too.
	if runtime.GOOS != "windows" {
		t.Setenv(pack.TokenEnvVar(host), "")
		helper := filepath.Join(t.TempDir(), "helper")
		if err := os.WriteFile(helper, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := pack.UpdateSessions(func(s *pack.Sessions) error {
			s.Delete(dead)
			s.Set(host, &pack.Session{CredentialHelper: helper, CreatedAt: time.Now()})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if out, err := auth(t, "", "status"); exitCode(err) != exitAuthUnchecked || !strings.Contains(out, "could not be checked") {
			t.Fatalf("status with a failing credential helper: exit %d\n%s", exitCode(err), out)
		}
	}
}

// TestExitCodes: run() turns an exitCodeError into the process's exit
// status, and every other failure into 1.
func TestExitCodes(t *testing.T) {
	host, _ := authRegistry(t)
	var stderr bytes.Buffer
	if code := run([]string{"auth", "status", "--offline"}, &stderr); code != 0 {
		t.Fatalf("auth status --offline: exit %d\n%s", code, stderr.String())
	}
	t.Setenv(pack.TokenEnvVar(host), "revoked")
	stderr.Reset()
	if code := run([]string{"auth", "status"}, &stderr); code != exitAuthRejected || !strings.Contains(stderr.String(), "Error: 1 of 1 registry credential(s) rejected") {
		t.Fatalf("auth status with a rejected token: exit %d\n%s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "Usage:") {
		t.Errorf("a failed check printed the usage text:\n%s", stderr.String())
	}
	t.Setenv(pack.TokenEnvVar(host), "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	ln.Close() //nolint:errcheck,gosec
	t.Setenv(pack.TokenEnvVar(dead), "whatever")
	stderr.Reset()
	if code := run([]string{"auth", "status"}, &stderr); code != exitAuthUnchecked {
		t.Fatalf("auth status with an unreachable registry: exit %d, want %d\n%s", code, exitAuthUnchecked, stderr.String())
	}
}

// TestAuthPortsAreCanonical is the regression test for "127.0.0.1:05600"
// and "127.0.0.1:5600" being two sessions: a port written with leading
// zeros is the same registry, the same session and the same variable.
func TestAuthPortsAreCanonical(t *testing.T) {
	sessions := filepath.Join(t.TempDir(), "sessions.json")
	t.Setenv("MOCKLY_SESSIONS_FILE", sessions)
	const padded, host = "127.0.0.1:05600", "127.0.0.1:5600"
	if got, err := registryHostArg(padded); err != nil || got != host {
		t.Fatalf("registryHostArg(%q) = %q, %v; want %q", padded, got, err, host)
	}
	if pack.TokenEnvVar(padded) != pack.TokenEnvVar(host) {
		t.Errorf("the two spellings have different token variables: %s and %s", pack.TokenEnvVar(padded), pack.TokenEnvVar(host))
	}
	if err := pack.UpdateSessions(func(s *pack.Sessions) error {
		s.Set(padded, &pack.Session{Token: "first"})
		s.Set(host, &pack.Session{Token: "second"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s, err := pack.LoadSessions()
	if err != nil || len(s.Sessions) != 1 || s.Get(padded) == nil || s.Get(padded).Token != "second" {
		t.Fatalf("sessions after storing under both spellings: %+v, %v; want one entry", s.Sessions, err)
	}
	if !strings.Contains(readFile(t, sessions), `"`+host+`"`) || strings.Contains(readFile(t, sessions), "05600") {
		t.Errorf("the store is not keyed by the canonical host:\n%s", readFile(t, sessions))
	}
	if out, err := auth(t, "", "status", "--offline"); err != nil || strings.Count(out, "127.0.0.1") != 1 {
		t.Fatalf("status --offline: %v\n%s", err, out)
	}
	if out, err := auth(t, "", "logout", padded); err != nil || !strings.Contains(out, "Logged out of "+host) {
		t.Fatalf("logout %s: %v\n%s", padded, err, out)
	}
	if storedSession(t, host) != nil {
		t.Fatal("the session is still stored")
	}
}

func TestExpiryText(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for at, want := range map[time.Time]string{
		now.Add(-time.Hour):          "expired 2026-12-31T23:00:00Z",
		now.Add(90 * time.Minute):    "expires 2027-01-01T01:30:00Z (in 1h30m0s)",
		now.Add(10 * 24 * time.Hour): "expires 2027-01-11T00:00:00Z (in 10 days)",
	} {
		if got := expiryText(at, now); got != want {
			t.Errorf("expiryText(%s) = %q, want %q", at, got, want)
		}
	}
	var b strings.Builder
	at := now.Add(48 * time.Hour)
	printIdentityScopes(&b, &pack.Identity{Name: "x", Publish: []string{"a"}, Read: []string{}, Admin: true, Expires: &at}, now)
	if got := b.String(); got != "  may read: a\n  admin: yes\n  expires 2027-01-03T00:00:00Z (in 2 days)\n" {
		t.Errorf("printIdentityScopes: %q", got)
	}
}
