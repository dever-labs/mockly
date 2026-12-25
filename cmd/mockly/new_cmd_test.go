package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNewRefusesToOverwrite is the regression test for `mockly new <dir>`
// overwriting an existing mockly.yaml: it only looked for pack.yaml.
func TestNewRefusesToOverwrite(t *testing.T) {
	mine := "# my mocks, hours of work\n"
	for name, existing := range map[string][]string{
		"mockly.yaml only": {"mockly.yaml"},
		"pack.yaml only":   {"pack.yaml"},
		"both":             {"pack.yaml", "mockly.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range existing {
				writeTestFile(t, filepath.Join(dir, f), mine)
			}
			var err error
			captureOutput(t, func() { err = execCmd(newCmd, dir) })
			if err == nil || !strings.Contains(err.Error(), "--force") {
				t.Fatalf("err = %v, want a refusal that mentions --force", err)
			}
			for _, f := range []string{"pack.yaml", "mockly.yaml"} {
				path := filepath.Join(dir, f)
				listed := strings.Contains(err.Error(), path)
				had := false
				for _, e := range existing {
					had = had || e == f
				}
				if listed != had {
					t.Errorf("err = %v: %s listed = %v, existed = %v", err, f, listed, had)
				}
				if had {
					if got := readFile(t, path); got != mine {
						t.Errorf("%s was overwritten: %q", f, got)
					}
				} else if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
					t.Errorf("%s was written although the command refused (stat err = %v)", f, statErr)
				}
			}

			// --force replaces them.
			captureOutput(t, func() { err = execCmd(newCmd, dir, "--force") })
			if err != nil {
				t.Fatalf("--force: %v", err)
			}
			if got := readFile(t, filepath.Join(dir, "mockly.yaml")); got != stubEntrypoint {
				t.Errorf("mockly.yaml after --force = %q", got)
			}
			if got := readFile(t, filepath.Join(dir, "pack.yaml")); !strings.Contains(got, "include:") {
				t.Errorf("pack.yaml after --force = %q", got)
			}
		})
	}

	// A fresh directory works, and what it scaffolds builds (the placeholder
	// description used to be invalid YAML: "description: TODO: one-line ...").
	dir := filepath.Join(t.TempDir(), "new-pack")
	var err error
	captureOutput(t, func() { err = execCmd(newCmd, dir) })
	if err != nil {
		t.Fatalf("fresh directory: %v", err)
	}
	captureOutput(t, func() { err = execCmd(packCmd, dir, "-t", "reg.example/team/new:1.0.0", "--dry-run") })
	if err != nil {
		t.Fatalf("the scaffolded pack does not build: %v", err)
	}
}
