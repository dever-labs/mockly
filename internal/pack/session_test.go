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
	if _, _, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:1.0.0")), nil, pack.InstallOptions{}); err != nil {
		t.Fatalf("install with no HOME: %v", err)
	}
}

// TestResolveTokenWithACorruptStore is the regression test for a malformed
// sessions.json failing every request: it is now a one-time warning naming
// the file, and the store is treated as empty — for reading. (What the auth
// commands do to such a store is TestUpdateSessionsAndUnusableStores.)
func TestResolveTokenWithACorruptStore(t *testing.T) {
	for name, tc := range map[string]struct {
		content string
		is      error
	}{
		"not json":       {"{not json", pack.ErrSessionsCorrupt},
		"future version": {`{"version": 99, "sessions": {"reg.example": {"token": "t"}}}`, pack.ErrSessionsVersion},
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "sessions.json")
			t.Setenv("MOCKLY_SESSIONS_FILE", p)
			writeFile(t, p, tc.content)
			warnings := captureSessionWarnings(t)

			for range 3 {
				if tok, err := pack.ResolveToken(context.Background(), "reg.example"); err != nil || tok != "" {
					t.Fatalf("unusable store: token %q, err %v; want anonymous access", tok, err)
				}
			}
			if len(*warnings) != 1 || !strings.Contains((*warnings)[0], p) {
				t.Fatalf("warnings = %q, want exactly one naming %s", *warnings, p)
			}
			if _, err := pack.LoadSessions(); !errors.Is(err, tc.is) || !strings.Contains(err.Error(), p) {
				t.Fatalf("LoadSessions: %v, want %v naming the file", err, tc.is)
			}
			// The env var still works.
			t.Setenv(pack.TokenEnvVar("reg.example"), "from-env")
			if tok, err := pack.ResolveToken(context.Background(), "reg.example"); err != nil || tok != "from-env" {
				t.Fatalf("unusable store, env token: %q, %v", tok, err)
			}
		})
	}
}

// TestUpdateSessionsAndUnusableStores is the regression test for `auth
// login` and `auth logout` replacing a sessions.json they could not use —
// every other host's credential with it, and no copy kept. What happens now
// depends on what is wrong with the store.
func TestUpdateSessionsAndUnusableStores(t *testing.T) {
	set := func(s *pack.Sessions) error {
		s.Set("reg.example", &pack.Session{Token: "new"})
		return nil
	}

	t.Run("not JSON: copied aside, then replaced", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "sessions.json")
		t.Setenv("MOCKLY_SESSIONS_FILE", p)
		const damaged = `{"version": 1, "sessions": {"other.example": {"token": "still-recoverable"}`
		writeFile(t, p, damaged)
		warnings := captureSessionWarnings(t)
		if err := pack.UpdateSessions(set); err != nil {
			t.Fatal(err)
		}
		got, err := pack.LoadSessions()
		if err != nil || got.Get("reg.example").Token != "new" || got.Version != pack.SessionsVersion || len(got.Sessions) != 1 {
			t.Fatalf("after update: %+v, %v", got, err)
		}
		backups, _ := filepath.Glob(p + ".corrupt-*")
		if len(backups) != 1 {
			t.Fatalf("backups of the damaged store: %v, want exactly one", backups)
		}
		if mustRead(t, backups[0]) != damaged {
			t.Errorf("the backup is not the damaged store byte for byte: %q", mustRead(t, backups[0]))
		}
		if fi, _ := os.Stat(backups[0]); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
			t.Errorf("backup mode = %o, want 0600 (it holds tokens)", fi.Mode().Perm())
		}
		if len(*warnings) != 1 || !strings.Contains((*warnings)[0], backups[0]) || !strings.Contains((*warnings)[0], p) {
			t.Errorf("warnings = %q, want one naming the store and its copy", *warnings)
		}
		// A second damaged store on the same day gets its own copy.
		writeFile(t, p, "{again")
		if err := pack.UpdateSessions(set); err != nil {
			t.Fatal(err)
		}
		if backups, _ := filepath.Glob(p + ".corrupt-*"); len(backups) != 2 {
			t.Errorf("backups after a second damaged store: %v, want two", backups)
		}
	})

	t.Run("not JSON and no room for a copy: left alone", func(t *testing.T) {
		if os.Geteuid() == 0 || runtime.GOOS == "windows" {
			t.Skip("needs directory permissions to be enforced")
		}
		dir := t.TempDir()
		p := filepath.Join(dir, "sessions.json")
		t.Setenv("MOCKLY_SESSIONS_FILE", p)
		writeFile(t, p, "{damaged")
		writeFile(t, p+".lock", "")
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(dir, 0o700) //nolint:errcheck
		captureSessionWarnings(t)
		if err := pack.UpdateSessions(set); err == nil || !errors.Is(err, pack.ErrSessionsCorrupt) || !strings.Contains(err.Error(), "left alone") {
			t.Fatalf("update of a damaged store that can't be copied: err = %v, want it refused", err)
		}
		if got := mustRead(t, p); got != "{damaged" {
			t.Fatalf("the store was changed without a copy: %q", got)
		}
	})

	t.Run("unknown version: refused, untouched", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "sessions.json")
		t.Setenv("MOCKLY_SESSIONS_FILE", p)
		const newer = `{"version": 2, "sessions": {"other.example": {"token": "kept", "refresh_token": "a field this build has never heard of"}}}`
		writeFile(t, p, newer)
		warnings := captureSessionWarnings(t)
		called := false
		err := pack.UpdateSessions(func(s *pack.Sessions) error { called = true; return set(s) })
		if !errors.Is(err, pack.ErrSessionsVersion) || errors.Is(err, pack.ErrSessionsCorrupt) {
			t.Fatalf("update of a version-2 store: err = %v, want ErrSessionsVersion", err)
		}
		for _, want := range []string{p, "version 2", "upgrade mockly"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q doesn't mention %q", err, want)
			}
		}
		if called {
			t.Error("the update ran against a store that can't be read")
		}
		if got := mustRead(t, p); got != newer {
			t.Fatalf("a store of an unknown version was modified:\n%s", got)
		}
		if backups, _ := filepath.Glob(p + ".*"); len(backups) > 1 { // the lock file
			t.Errorf("files next to the untouched store: %v", backups)
		}
		if len(*warnings) != 0 {
			t.Errorf("warnings = %q", *warnings)
		}
		// A store with no version at all is not this build's either.
		writeFile(t, p, `{"sessions": {"other.example": {"token": "kept"}}}`)
		if err := pack.UpdateSessions(set); !errors.Is(err, pack.ErrSessionsVersion) {
			t.Fatalf("update of a store with no version: err = %v", err)
		}
	})

	t.Run("unreadable: an error, not an empty store", func(t *testing.T) {
		// A directory where the store should be.
		p := filepath.Join(t.TempDir(), "sessions.json")
		t.Setenv("MOCKLY_SESSIONS_FILE", p)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		called := false
		err := pack.UpdateSessions(func(s *pack.Sessions) error { called = true; return set(s) })
		if err == nil || called || errors.Is(err, pack.ErrSessionsCorrupt) {
			t.Fatalf("update with a directory in the store's place: err = %v (update ran: %v); want a plain error and no update", err, called)
		}
		if fi, serr := os.Stat(p); serr != nil || !fi.IsDir() {
			t.Fatalf("the directory was replaced: %v", serr)
		}

		if os.Geteuid() == 0 || runtime.GOOS == "windows" {
			return
		}
		// A store this user may not read.
		p = filepath.Join(t.TempDir(), "sessions.json")
		t.Setenv("MOCKLY_SESSIONS_FILE", p)
		const theirs = `{"version": 1, "sessions": {"other.example": {"token": "kept"}}}`
		writeFile(t, p, theirs)
		if err := os.Chmod(p, 0o000); err != nil {
			t.Fatal(err)
		}
		called = false
		err = pack.UpdateSessions(func(s *pack.Sessions) error { called = true; return set(s) })
		if err == nil || called {
			t.Fatalf("update of an unreadable store: err = %v (update ran: %v)", err, called)
		}
		if err := os.Chmod(p, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, p); got != theirs {
			t.Fatalf("an unreadable store was replaced: %q", got)
		}
	})
}

// TestSessionStoreIsWrittenThroughASymlink is the regression test for a
// symlinked sessions.json being replaced by a regular file: the link's
// target — the real store — kept the token `auth logout` had just reported
// as removed.
func TestSessionStoreIsWrittenThroughASymlink(t *testing.T) {
	real := filepath.Join(t.TempDir(), "vault", "sessions.json")
	if err := os.MkdirAll(filepath.Dir(real), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "sessions.json")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Setenv("MOCKLY_SESSIONS_FILE", link)

	// Login: through a link whose target doesn't exist yet.
	if err := pack.UpdateSessions(func(s *pack.Sessions) error {
		s.Set("reg.example", &pack.Session{Token: "the-secret-token"})
		s.Set("other.example", &pack.Session{Token: "another"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	isLink := func() {
		t.Helper()
		if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("sessions.json is no longer a symlink: %v, %v", fi, err)
		}
	}
	isLink()
	if !strings.Contains(mustRead(t, real), "the-secret-token") {
		t.Fatalf("the token was not written to the link's target:\n%s", mustRead(t, real))
	}
	// Logout.
	if err := pack.UpdateSessions(func(s *pack.Sessions) error {
		if !s.Delete("reg.example") {
			t.Error("the session stored through the link was not found")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	isLink()
	if got := mustRead(t, real); strings.Contains(got, "the-secret-token") || !strings.Contains(got, "another") {
		t.Fatalf("after logout the real store holds:\n%s\nwant the removed token gone and the other host kept", got)
	}
	if tok, err := pack.ResolveToken(context.Background(), "reg.example"); err != nil || tok != "" {
		t.Fatalf("token after logout: %q, %v", tok, err)
	}
}

// TestCredentialHelperIsBounded: a helper that hangs is stopped when the
// caller's context ends, or after the 30s cap, and its output is then not
// waited for — the regression being a helper that left a child process
// holding its stdout, which kept a 1s timeout waiting for 20s.
func TestCredentialHelperIsBounded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script helper")
	}
	dir := t.TempDir()
	helper := filepath.Join(dir, "hang")
	// The background sleep inherits stdout and outlives the helper.
	writeFile(t, helper, "#!/bin/sh\nsleep 60 &\nsleep 60\n")
	if err := os.Chmod(helper, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := pack.CredentialHelperTimeout(); got != 30*time.Second {
		t.Errorf("the helper cap is %s, want 30s", got)
	}

	t.Run("the caller's context", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := pack.RunCredentialHelper(ctx, helper, "reg.example")
		took := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "did not answer") {
			t.Fatalf("a hanging helper: err = %v", err)
		}
		if took > 6*time.Second {
			t.Fatalf("a hanging helper held a 300ms context for %s", took)
		}
	})
	t.Run("the cap", func(t *testing.T) {
		defer pack.SetCredentialHelperTimeout(300 * time.Millisecond)()
		start := time.Now()
		_, err := pack.RunCredentialHelper(context.Background(), helper, "reg.example")
		took := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "did not answer") {
			t.Fatalf("a hanging helper with no deadline from the caller: err = %v", err)
		}
		if took > 6*time.Second {
			t.Fatalf("a hanging helper ran for %s against a 300ms cap", took)
		}
	})
}

// TestCredentialHelperEnvironmentAndErrors: a helper does not see the
// registry tokens in the environment, and what it writes to stderr reaches
// an error message only as a short, single-line, printable excerpt.
func TestCredentialHelperEnvironmentAndErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script helper")
	}
	dir := t.TempDir()
	helper := func(name, script string) string {
		p := filepath.Join(dir, name)
		writeFile(t, p, "#!/bin/sh\n"+script)
		if err := os.Chmod(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Setenv(pack.TokenEnvVar("other.example"), "another-registrys-token")
	t.Setenv(pack.TokenEnvVar("reg.example"), "this-registrys-token")
	t.Setenv("HELPER_NEEDS_THIS", "cloud-credentials")
	env := helper("env", `echo "tokens=[$(env | grep -c '^MOCKLY_REGISTRY_TOKEN_')] other=[$HELPER_NEEDS_THIS] path=[${PATH:+set}]"`)
	got, err := pack.RunCredentialHelper(context.Background(), env, "reg.example")
	if err != nil || got != "tokens=[0] other=[cloud-credentials] path=[set]" {
		t.Fatalf("the helper's environment: %q, %v; want no registry tokens, and the rest intact", got, err)
	}

	noisy := helper("noisy", `printf 'line one\n\033[31mred\033[0m\tand\001control\n' >&2; head -c 100000 /dev/zero | tr '\0' 'x' >&2; exit 3`)
	_, err = pack.RunCredentialHelper(context.Background(), noisy, "reg.example")
	if err == nil {
		t.Fatal("a failing helper returned no error")
	}
	msg := err.Error()
	if len(msg) > 600 {
		t.Errorf("the error carries %d bytes of the helper's stderr", len(msg))
	}
	if strings.ContainsAny(msg, "\n\x1b\x01\t") {
		t.Errorf("the error carries control characters from the helper's stderr: %q", msg)
	}
	if !strings.Contains(msg, "line one") || !strings.Contains(msg, "exit status 3") {
		t.Errorf("the error lost the helper's own words: %q", msg)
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
