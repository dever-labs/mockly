package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

func writePackSource(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"pack.yaml":   "description: d\n",
		"mockly.yaml": "protocols:\n  http:\n    enabled: true\n    port: 8080\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestPublishInput(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	src := writePackSource(t)
	const refStr = "reg.example/team/api:1.0.0"

	// A ref with no local build points at `mockly pack`.
	if _, _, err := publishInput(refStr, ""); err == nil || !strings.Contains(err.Error(), "mockly pack") {
		t.Fatalf("unbuilt ref: %v", err)
	}
	// Ranges and fragments can't be published.
	for _, bad := range []string{"reg.example/team/api:^1.0.0", "reg.example/team/api", "reg.example/team/api:1.0.0#m"} {
		if _, _, err := publishInput(bad, ""); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
	// A path needs -t; a ref must not get one.
	if _, _, err := publishInput(src, ""); err == nil || !strings.Contains(err.Error(), "-t") {
		t.Fatalf("dir without -t: %v", err)
	}
	if _, _, err := publishInput(refStr, refStr); err == nil {
		t.Fatal("-t with a ref argument accepted")
	}

	// A source dir builds inline, without touching the build store.
	ref, data, err := publishInput(src, refStr)
	if err != nil || ref.String() != refStr || len(data) == 0 {
		t.Fatalf("dir: %v %d %v", ref, len(data), err)
	}
	if _, err := pack.ReadArchive(data); err != nil {
		t.Fatal(err)
	}
	storePath, _ := pack.BuildStorePath(ref)
	if _, err := os.Stat(storePath); !os.IsNotExist(err) {
		t.Fatalf("inline publish wrote to the build store: %v", err)
	}

	// After `mockly pack`, the bare ref finds the build; a tarball path works with -t.
	if _, err := pack.Build(src, ref, pack.BuildOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, data2, err := publishInput(refStr, ""); err != nil || len(data2) == 0 {
		t.Fatalf("built ref: %v", err)
	}
	if _, data3, err := publishInput(storePath, refStr); err != nil || len(data3) == 0 {
		t.Fatalf("tarball path: %v", err)
	}
}
