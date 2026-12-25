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
		t.Skipf("SKIPPED: this test needs a named pipe and mkfifo failed here (%v); the same check is covered for symlinks and directories by TestCacheEntryDamage", err)
	}
	if err := stored.Verify(); err == nil || !strings.Contains(err.Error(), `"pipe" is not a regular file`) {
		t.Fatalf("Verify = %v", err)
	}
}

// TestBuildRefusesSpecialFiles: an include glob that matches something that
// is neither a file nor a directory (here a named pipe, which Build would
// otherwise block on for ever) fails the build by name.
func TestBuildRefusesSpecialFiles(t *testing.T) {
	src := sampleSource(t)
	if err := syscall.Mkfifo(filepath.Join(src, "fixtures", "pipe"), 0o644); err != nil {
		t.Skipf("SKIPPED: this test needs a named pipe and mkfifo failed here (%v); Build's not-a-regular-file check is not covered on this platform", err)
	}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	// The dry run first: it must refuse too, and it never opens the files.
	for _, opts := range []pack.BuildOptions{{DryRun: true}, {OutputPath: filepath.Join(t.TempDir(), "p.tar.gz")}} {
		_, err := pack.Build(src, ref, opts)
		if err == nil || !strings.Contains(err.Error(), `cannot bundle "fixtures/pipe": not a regular file`) {
			t.Fatalf("Build(%+v): err = %v", opts, err)
		}
	}
}
