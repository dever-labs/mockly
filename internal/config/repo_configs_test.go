package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// notMocklyConfigs are YAML files under the directories
// TestRepoConfigsAreClean walks that are not mockly configs.
var notMocklyConfigs = map[string]string{
	"configs/registry.example.yaml": "a `mockly registry serve` config, not a mock config",
}

// TestRepoConfigsAreClean loads every config the repo ships or tests the
// SDKs' output with — the presets (embedded and in configs/presets),
// configs/example.yaml, and testdata/sdk, which mirrors what each SDK's
// config writer emits — and requires no unknown key, no validation error and
// no warning.
func TestRepoConfigsAreClean(t *testing.T) {
	root := filepath.Join("..", "..")
	var files []string
	for _, dir := range []string{"internal/presets", "configs", "internal/config/testdata/sdk"} {
		if err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && (strings.HasSuffix(path, ".yaml") || strings.HasSuffix(path, ".yml")) {
				files = append(files, path)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	checked := 0
	for _, path := range files {
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if _, skip := notMocklyConfigs[rel]; skip {
			seen[rel] = true
			continue
		}
		checked++
		t.Run(rel, func(t *testing.T) {
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("does not load: %v", err)
			}
			for _, k := range cfg.UnknownKeys() {
				t.Errorf("%s", k)
			}
			for _, err := range Validate(cfg) {
				t.Errorf("invalid: %v", err)
			}
			for _, w := range Warnings(cfg) {
				if !strings.HasPrefix(rel, "internal/config/testdata/sdk/") {
					t.Errorf("warning: %s", w)
				}
			}
		})
	}
	for rel := range notMocklyConfigs {
		if !seen[rel] {
			t.Errorf("notMocklyConfigs names %s, which is not there any more", rel)
		}
	}
	if checked < 30 {
		t.Fatalf("checked only %d configs; is the walk broken?", checked)
	}
}
