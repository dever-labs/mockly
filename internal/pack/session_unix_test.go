//go:build !windows

package pack_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestSessionStoreIsPrivate: the store's directory is created owner-only,
// and so is the store, whatever mode a file already there had.
func TestSessionStoreIsPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", ".mockly")
	p := filepath.Join(dir, "sessions.json")
	t.Setenv("MOCKLY_SESSIONS_FILE", p)
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	if err := pack.UpdateSessions(func(s *pack.Sessions) error {
		s.Set("reg.example", &pack.Session{Token: "t"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Dir(dir): 0o700, p: 0o600} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s has mode %o, want %o", path, fi.Mode().Perm(), want)
		}
	}
	// A store someone made world-readable is tightened by the next write.
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := pack.UpdateSessions(func(s *pack.Sessions) error {
		s.Set("other.example", &pack.Session{Token: "t2"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Errorf("the store has mode %o after a write, want 0600", fi.Mode().Perm())
	}
}
