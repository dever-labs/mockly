package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestPacksInIncludedFileAreRefused is the regression test for packs:
// declared in an included file being dropped without a word: `start` ran
// with none of the packs' mocks, and --frozen-lockfile passed with no
// mockly.lock at all. It is an error on every path that loads the config.
func TestPacksInIncludedFileAreRefused(t *testing.T) {
	for name, layout := range map[string]func(f *packFixture) string{
		"include:": func(f *packFixture) string {
			writeTestFile(t, f.cfgPath, "include: [more.yaml]\nprotocols:\n  http:\n    enabled: true\n    port: 8080\n")
			writeTestFile(t, filepath.Join(filepath.Dir(f.cfgPath), "more.yaml"), "packs:\n  - ref: "+f.host+"/team/api:1.0.0\n")
			return f.cfgPath
		},
		"directory mode": func(f *packFixture) string {
			writeTestFile(t, f.cfgPath, "protocols:\n  http:\n    enabled: true\n    port: 8080\n")
			writeTestFile(t, filepath.Join(filepath.Dir(f.cfgPath), "more.yaml"), "packs:\n  - ref: "+f.host+"/team/api:1.0.0\n")
			return filepath.Dir(f.cfgPath)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t, "")
			f.publish("team/api:1.0.0", "/x")
			f.cfgPath = layout(f)
			f.requests.Store(0)

			for what, run := range map[string]func() error{
				"start":                   func() error { _, err := f.start(pack.InstallOptions{}); return err },
				"start --frozen-lockfile": func() error { _, err := f.start(pack.InstallOptions{Mode: pack.ModeFrozen}); return err },
				"reload":                  func() error { _, err := testReload(t, f.cfgPath, false); return err },
				"fetch":                   func() error { return f.run(fetchCmd) },
				"update":                  func() error { return f.run(updateCmd) },
				"config validate":         func() error { return f.run(configValidateCmd, f.cfgPath) },
			} {
				err := run()
				if err == nil || !strings.Contains(err.Error(), "more.yaml") || !strings.Contains(err.Error(), "declare packs in the top-level config") {
					t.Errorf("%s: err = %v, want the included packs: refused, naming more.yaml", what, err)
				}
			}
			if n := f.requests.Load(); n != 0 {
				t.Errorf("%d registry request(s) made for a config that does not load", n)
			}
			if _, err := os.Stat(f.lockPath); !os.IsNotExist(err) {
				t.Errorf("mockly.lock was written (stat err = %v)", err)
			}
		})
	}

	// An included file with an empty packs: key is not a declaration.
	f := newPackFixture(t, "include: [more.yaml]\nprotocols:\n  http:\n    enabled: true\n    port: 8080\n")
	writeTestFile(t, filepath.Join(filepath.Dir(f.cfgPath), "more.yaml"), "packs:\n")
	f.mustStart(pack.InstallOptions{})
}
