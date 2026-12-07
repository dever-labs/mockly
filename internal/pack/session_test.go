package pack_test

import (
	"os"
	"path/filepath"
	"runtime"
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

	if tok, err := pack.ResolveToken(host); err != nil || tok != "" {
		t.Fatalf("no credentials: %q, %v", tok, err)
	}
	s, _ := pack.LoadSessions()
	s.Sessions[host] = &pack.Session{Token: "stored"}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if tok, _ := pack.ResolveToken(host); tok != "stored" {
		t.Fatalf("stored session: %q", tok)
	}
	t.Setenv(pack.TokenEnvVar(host), "from-env")
	if tok, _ := pack.ResolveToken(host); tok != "from-env" {
		t.Fatalf("env var must win: %q", tok)
	}
	if tok, _ := pack.ResolveToken("other.example"); tok != "" {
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

	if tok, err := pack.RunCredentialHelper(bare, "reg.example"); err != nil || tok != "tok-for-reg.example" {
		t.Fatalf("bare helper: %q, %v", tok, err)
	}
	if tok, err := pack.RunCredentialHelper(docker, "reg.example"); err != nil || tok != "docker-secret" {
		t.Fatalf("docker helper: %q, %v", tok, err)
	}
	if _, err := pack.RunCredentialHelper(failing, "reg.example"); err == nil {
		t.Fatal("failing helper returned no error")
	}
	if _, err := pack.RunCredentialHelper(empty, "reg.example"); err == nil {
		t.Fatal("empty helper output returned no error")
	}

	s, _ := pack.LoadSessions()
	s.Sessions["reg.example"] = &pack.Session{CredentialHelper: bare}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	if tok, err := pack.ResolveToken("reg.example"); err != nil || tok != "tok-for-reg.example" {
		t.Fatalf("session with helper: %q, %v", tok, err)
	}
}
