package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoad_PacksInIncludedFileIsAnError is the regression test for packs:
// declared in an included file being dropped silently by the include merge.
func TestLoad_PacksInIncludedFileIsAnError(t *testing.T) {
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	main := filepath.Join(dir, "mockly.yaml")
	write(main, "include: [more.yaml]\npacks:\n  - ref: team/own:1.0.0\n")
	write(filepath.Join(dir, "more.yaml"), "packs:\n  - ref: team/a:1.0.0\n  - ref: team/b:1.0.0\n")

	for name, load := range map[string]func(string) (*Config, error){"Load": Load, "LoadSandboxed": LoadSandboxed} {
		_, err := load(main)
		if err == nil {
			t.Fatalf("%s: an included packs: list was accepted", name)
		}
		for _, want := range []string{"more.yaml", "declare packs in the top-level config", main, "2 entries"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: err = %v, want it to mention %q", name, err, want)
			}
		}
	}
	// Directory mode includes sibling files the same way.
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "declare packs in the top-level config") {
		t.Errorf("directory mode: err = %v", err)
	}

	// The top-level list itself is untouched by includes without packs.
	write(filepath.Join(dir, "more.yaml"), "packs: []\nscenarios: []\n")
	cfg, err := Load(main)
	if err != nil || len(cfg.Packs) != 1 || cfg.Packs[0].Ref != "team/own:1.0.0" {
		t.Fatalf("cfg.Packs = %+v, err = %v", cfg, err)
	}
}
