package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestSavePackRefTreatsNullPacksAsEmpty is the regression test for --save
// failing with "packs: is not a list" on a bare "packs:" key.
func TestSavePackRefTreatsNullPacksAsEmpty(t *testing.T) {
	for _, orig := range []string{"packs:\n", "packs: null\n", "packs: ~\n", "packs: []\n"} {
		path := filepath.Join(t.TempDir(), "mockly.yaml")
		writeTestFile(t, path, orig)
		if err := savePackRef(path, "team/api"); err != nil {
			t.Errorf("%q: %v", orig, err)
			continue
		}
		if got := readFile(t, path); got != "packs:\n  - ref: team/api\n" {
			t.Errorf("%q: got %q", orig, got)
		}
	}
	// Anything else under packs: is still refused, without touching the file.
	path := filepath.Join(t.TempDir(), "mockly.yaml")
	writeTestFile(t, path, "packs: nope\n")
	if err := savePackRef(path, "team/api"); err == nil || !strings.Contains(err.Error(), "not a list") {
		t.Fatalf("err = %v", err)
	}
	if got := readFile(t, path); got != "packs: nope\n" {
		t.Fatalf("file changed: %q", got)
	}
}

func TestSavePackRefLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mockly.yaml")
	writeTestFile(t, path, "packs: []\n")
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := savePackRef(path, "team/api"); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("directory holds %d entries after an atomic save, want 1", len(entries))
	}
	if fi, _ := os.Stat(path); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want the original 600", fi.Mode().Perm())
	}
}
