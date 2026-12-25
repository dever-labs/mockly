//go:build !windows

package pack_test

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestVerifyRejectsNonRegularFiles: a fifo (or any other special file) in
// the extracted tree is not something a tarball of regular files produced.
func TestVerifyRejectsNonRegularFiles(t *testing.T) {
	tarball, integrity, _ := cacheFixture(t)
	stored, err := pack.StoreCached(integrity, tarball)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(stored.Dir, "pipe"), 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	if err := stored.Verify(); err == nil || !strings.Contains(err.Error(), `"pipe" is not a regular file`) {
		t.Fatalf("Verify = %v", err)
	}
}
