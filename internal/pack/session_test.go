package pack_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

func TestSessionsSaveLoadAndPermissions(t *testing.T) {
	p := filepath.Join(t.TempDir(), "nested", "sessions.json")
	t.Setenv("MOCKLY_SESSIONS_FILE", p)

	s, err := pack.LoadSessions()
	if err != nil || len(s.Sessions) != 0 {
		t.Fatalf("empty store: %+v, %v", s, err)
	}
	s.Sessions["reg.example"] = &pack.Session{Token: "tok", CreatedAt: time.Now()}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("sessions file mode = %v, %v; want 0600", fi.Mode().Perm(), err)
		}
	}
	got, err := pack.LoadSessions()
	if err != nil || got.Sessions["reg.example"].Token != "tok" {
		t.Fatalf("reload: %+v, %v", got, err)
	}
}

func TestResolveTokenPrecedence(t *testing.T) {
	t.Setenv("MOCKLY_SESSIONS_FILE", filepath.Join(t.TempDir(), "s.json"))
	host := "reg.example:5000"

	if tok, err := pack.ResolveToken(context.Background(), host); err != nil || tok != "" {
		t.Fatalf("no credentials: %q, %v", tok, err)
	}
	s, _ := pack.LoadSessions()
	s.Sessions[host] = &pack.Session{Token: "stored"}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if tok, _ := pack.ResolveToken(context.Background(), host); tok != "stored" {
		t.Fatalf("stored session: %q", tok)
	}
	t.Setenv(pack.TokenEnvVar(host), "from-env")
	if tok, _ := pack.ResolveToken(context.Background(), host); tok != "from-env" {
		t.Fatalf("env var must win: %q", tok)
	}
	if tok, _ := pack.ResolveToken(context.Background(), "other.example"); tok != "" {
		t.Fatalf("other host: %q", tok)
	}
}

func TestCredentialHelper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script helper")
	}
	dir := t.TempDir()
	t.Setenv("MOCKLY_SESSIONS_FILE", filepath.Join(dir, "s.json"))

	helper := func(name, script string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Bare token; echoes the host it was given on stdin to prove the protocol.
	bare := helper("bare", `[ "$1" = get ] || exit 2; read host; echo "tok-for-$host"`)
	docker := helper("docker", `read host; echo '{"ServerURL":"'$host'","Username":"u","Secret":"docker-secret"}'`)
	failing := helper("fail", `echo "nope" >&2; exit 1`)
	empty := helper("empty", `exit 0`)

	if tok, err := pack.RunCredentialHelper(context.Background(), bare, "reg.example"); err != nil || tok != "tok-for-reg.example" {
		t.Fatalf("bare helper: %q, %v", tok, err)
	}
	if tok, err := pack.RunCredentialHelper(context.Background(), docker, "reg.example"); err != nil || tok != "docker-secret" {
		t.Fatalf("docker helper: %q, %v", tok, err)
	}
	if _, err := pack.RunCredentialHelper(context.Background(), failing, "reg.example"); err == nil {
		t.Fatal("failing helper returned no error")
	}
	if _, err := pack.RunCredentialHelper(context.Background(), empty, "reg.example"); err == nil {
		t.Fatal("empty helper output returned no error")
	}

	s, _ := pack.LoadSessions()
	s.Sessions["reg.example"] = &pack.Session{CredentialHelper: bare}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if tok, err := pack.ResolveToken(context.Background(), "reg.example"); err != nil || tok != "tok-for-reg.example" {
		t.Fatalf("session with helper: %q, %v", tok, err)
	}
}

// captureSessionWarnings collects the session-store warnings issued during
// the test instead of printing them.
func captureSessionWarnings(t *testing.T) *[]string {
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

// TestResolveTokenWithoutAHomeDirectory is the regression test for every
// fetch failing — even from a registry needing no auth — when the session
// store can't be located (HOME unset: minimal containers, systemd units).
func TestResolveTokenWithoutAHomeDirectory(t *testing.T) {
	t.Setenv("MOCKLY_SESSIONS_FILE", "")
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	t.Setenv("home", "") // plan9
	if _, err := pack.SessionsPath(); err == nil {
		t.Skip("this platform locates a home directory without HOME")
	}

	if tok, err := pack.ResolveToken(context.Background(), "reg.example"); err != nil || tok != "" {
		t.Fatalf("no HOME: token %q, err %v; want anonymous access", tok, err)
	}
	// An explicit env-var token needs no session store at all.
	t.Setenv(pack.TokenEnvVar("reg.example"), "from-env")
	if tok, err := pack.ResolveToken(context.Background(), "reg.example"); err != nil || tok != "from-env" {
		t.Fatalf("no HOME, env token: %q, %v", tok, err)
	}

	// End to end: a public registry is fetched from with no HOME.
	t.Setenv(pack.TokenEnvVar("reg.example"), "")
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	if _, _, err := installer().Install(context.Background(), specs(reg.ref("team/api:1.0.0")), nil, pack.InstallOptions{}); err != nil {
		t.Fatalf("install with no HOME: %v", err)
	}
}

// TestResolveTokenWithACorruptStore is the regression test for a malformed
// sessions.json failing every request: it is now a one-time warning naming
// the file, and the store is treated as empty.
func TestResolveTokenWithACorruptStore(t *testing.T) {
	for name, content := range map[string]string{
		"not json":       "{not json",
		"future version": `{"version": 99, "sessions": {"reg.example": {"token": "t"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "sessions.json")
			t.Setenv("MOCKLY_SESSIONS_FILE", p)
			writeFile(t, p, content)
			warnings := captureSessionWarnings(t)

			for range 3 {
				if tok, err := pack.ResolveToken(context.Background(), "reg.example"); err != nil || tok != "" {
					t.Fatalf("corrupt store: token %q, err %v; want anonymous access", tok, err)
				}
			}
			if len(*warnings) != 1 || !strings.Contains((*warnings)[0], p) {
				t.Fatalf("warnings = %q, want exactly one naming %s", *warnings, p)
			}
			if _, err := pack.LoadSessions(); !errors.Is(err, pack.ErrSessionsCorrupt) || !strings.Contains(err.Error(), p) {
				t.Fatalf("LoadSessions: %v, want ErrSessionsCorrupt naming the file", err)
			}
			// The env var still works.
			t.Setenv(pack.TokenEnvVar("reg.example"), "from-env")
			if tok, err := pack.ResolveToken(context.Background(), "reg.example"); err != nil || tok != "from-env" {
				t.Fatalf("corrupt store, env token: %q, %v", tok, err)
			}

			// UpdateSessions replaces it, which is how login/logout recover.
			if err := pack.UpdateSessions(func(s *pack.Sessions) error {
				if len(s.Sessions) != 0 {
					t.Errorf("a corrupt store was not treated as empty: %+v", s.Sessions)
				}
				s.Set("reg.example", &pack.Session{Token: "new"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			got, err := pack.LoadSessions()
			if err != nil || got.Get("reg.example").Token != "new" || got.Version != pack.SessionsVersion {
				t.Fatalf("after update: %+v, %v", got, err)
			}
		})
	}
}

func TestSessionHostsAreNormalised(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sessions.json")
	t.Setenv("MOCKLY_SESSIONS_FILE", p)

	for in, want := range map[string]string{
		"Registry.Acme.Internal":       "registry.acme.internal",
		"registry.acme.internal.":      "registry.acme.internal",
		"Registry.Acme.Internal.:5000": "registry.acme.internal:5000",
		"[::1]:5000":                   "[::1]:5000",
		"[::1]":                        "[::1]",
	} {
		if got := pack.NormalizeHost(in); got != want {
			t.Errorf("NormalizeHost(%q) = %q, want %q", in, got, want)
		}
	}

	if err := pack.UpdateSessions(func(s *pack.Sessions) error {
		s.Set("Registry.Acme.Internal.", &pack.Session{Token: "tok"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"registry.acme.internal", "REGISTRY.ACME.INTERNAL", "registry.acme.internal."} {
		if tok, err := pack.ResolveToken(context.Background(), host); err != nil || tok != "tok" {
			t.Errorf("ResolveToken(%q) = %q, %v", host, tok, err)
		}
	}
	// A store written before normalisation, with a mixed-case key, still resolves.
	writeFile(t, p, `{"version": 1, "sessions": {"Old.Example": {"token": "old"}}}`)
	if tok, _ := pack.ResolveToken(context.Background(), "old.example"); tok != "old" {
		t.Errorf("mixed-case stored key: token %q", tok)
	}
	if pack.TokenEnvVar("Reg.Example.") != pack.TokenEnvVar("reg.example") {
		t.Error("TokenEnvVar differs for the same host written two ways")
	}
}

// TestUpdateSessionsIsSerialised is the regression test for concurrent
// `mockly auth login` runs doing an unlocked read-modify-write and losing
// each other's sessions.
func TestUpdateSessionsIsSerialised(t *testing.T) {
	t.Setenv("MOCKLY_SESSIONS_FILE", filepath.Join(t.TempDir(), "nested", "sessions.json"))
	const n = 24
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- pack.UpdateSessions(func(s *pack.Sessions) error {
				s.Set(fmt.Sprintf("reg%d.example", i), &pack.Session{Token: "t"})
				return nil
			})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	s, err := pack.LoadSessions()
	if err != nil || len(s.Sessions) != n {
		t.Fatalf("%d of %d concurrent logins survived (err %v)", len(s.Sessions), n, err)
	}
	// A failed update writes nothing.
	boom := errors.New("boom")
	if err := pack.UpdateSessions(func(s *pack.Sessions) error {
		s.Delete("reg0.example")
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if s, _ := pack.LoadSessions(); s.Get("reg0.example") == nil {
		t.Fatal("a failed update was saved")
	}
}

func TestFileLockExcludesASecondHolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file locks are a no-op on Windows")
	}
	p := filepath.Join(t.TempDir(), "x.lock")
	first, err := pack.TryLockFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pack.TryLockFile(p); !errors.Is(err, pack.ErrLocked) {
		t.Fatalf("second lock: err = %v, want ErrLocked", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := pack.AcquireFileLock(ctx, p); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting on a held lock: err = %v, want a deadline error", err)
	}
	if err := first.Unlock(); err != nil {
		t.Fatal(err)
	}
	second, err := pack.TryLockFile(p)
	if err != nil {
		t.Fatalf("lock after unlock: %v", err)
	}
	second.Unlock() //nolint:errcheck,gosec
}

// TestTokenEnvConflict is the regression test for two distinct hosts sharing
// one MOCKLY_REGISTRY_TOKEN_* variable ("." and "-" both become "_"), which
// would send the real registry's token to a lookalike host named in a config.
func TestTokenEnvConflict(t *testing.T) {
	real, lookalike := "packs.acme.com", "packs-acme.com"
	if pack.TokenEnvVar(real) != pack.TokenEnvVar(lookalike) {
		t.Fatal("test premise: the two hosts share an env var")
	}
	hosts := []string{real, lookalike, "other.example"}
	if err := pack.TokenEnvConflict(hosts); err != nil {
		t.Fatalf("variable not set: %v", err)
	}
	t.Setenv(pack.TokenEnvVar(real), "secret")
	err := pack.TokenEnvConflict(hosts)
	if err == nil || !strings.Contains(err.Error(), real) || !strings.Contains(err.Error(), lookalike) ||
		!strings.Contains(err.Error(), pack.TokenEnvVar(real)) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("err = %v, want one naming the variable and both hosts (never the token)", err)
	}
	// The same host written two ways is one host.
	if err := pack.TokenEnvConflict([]string{real, "Packs.Acme.Com.", "other.example"}); err != nil {
		t.Fatalf("same host twice: %v", err)
	}

	// Install refuses before making any request.
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	var requests int
	var mu sync.Mutex
	in := installer()
	in.Client.HTTP.Transport = roundTripFunc(func() {
		mu.Lock()
		defer mu.Unlock()
		requests++
	})
	_, _, err = in.Install(context.Background(), specs(mustRef(t, real+"/team/api:1.0.0"), mustRef(t, lookalike+"/team/api2:1.0.0")), nil, pack.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "refusing to send a registry token") {
		t.Fatalf("Install: err = %v", err)
	}
	if requests != 0 {
		t.Fatalf("%d request(s) were made before the conflict was reported", requests)
	}
}
