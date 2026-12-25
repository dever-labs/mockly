package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/presets"
)

// scaffold runs `mockly new <dir> [args...]` through the command itself and
// returns the directory.
func scaffold(t *testing.T, args ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "pack")
	cmd := newCmd()
	cmd.SetArgs(append([]string{dir}, args...))
	if err := cmd.Execute(); err != nil {
		t.Fatalf("mockly new %v: %v", args, err)
	}
	return dir
}

// buildScaffold builds a scaffolded directory untouched — exactly what the
// "Next:" hint printed by `mockly new` tells the user to do.
func buildScaffold(t *testing.T, dir string) *pack.BuildResult {
	t.Helper()
	ref, err := pack.ParseReference("reg.example/team/scaffold:1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	res, err := pack.Build(dir, ref, pack.BuildOptions{OutputPath: filepath.Join(t.TempDir(), pack.TarballName)})
	if err != nil {
		t.Fatalf("a freshly scaffolded pack must build as is: %v\n%s:\n%s", err, pack.PackFileName, readFile(t, filepath.Join(dir, pack.PackFileName)))
	}
	return res
}

// A regression test for the scaffold writing `description: TODO: ...`, an
// unquoted "colon space" that made pack.yaml invalid YAML.
func TestNewScaffoldBuilds(t *testing.T) {
	dir := scaffold(t)
	res := buildScaffold(t, dir)

	pf, err := pack.LoadPackFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if pf.Description != "TODO: one-line description of this mock pack" || pf.License != "MIT" {
		t.Errorf("scaffolded metadata read back as %+v", pf)
	}
	if res.Info.Description != pf.Description {
		t.Errorf("info.json description = %q, want %q", res.Info.Description, pf.Description)
	}
	// The tarball it wrote is a pack a registry would accept.
	data, err := os.ReadFile(res.TarballPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pack.ReadArchive(data); err != nil {
		t.Errorf("built tarball is not a valid pack: %v", err)
	}
}

func TestNewScaffoldFromEveryPresetBuilds(t *testing.T) {
	for _, p := range presets.All {
		t.Run(p.Name, func(t *testing.T) {
			dir := scaffold(t, "--from-preset", p.Name)
			res := buildScaffold(t, dir)
			if res.Info.Description != p.Description {
				t.Errorf("description = %q, want the preset's %q", res.Info.Description, p.Description)
			}
		})
	}
}

func TestScaffoldPackYAMLQuotesFreeText(t *testing.T) {
	for _, description := range []string{
		"TODO: one-line description",
		"plain words",
		"ends with a colon:",
		`has "double" and 'single' quotes`,
		"# not a comment",
		"- not a list",
		"{not: a map}",
		"yes",
		"1.0",
		"two\nlines",
		" padded ",
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, pack.PackFileName), []byte(scaffoldPackYAML(description, "", []string{"a: b", "true"})), 0o644); err != nil {
			t.Fatal(err)
		}
		pf, err := pack.LoadPackFile(dir)
		if err != nil {
			t.Errorf("%q: %v", description, err)
			continue
		}
		if pf.Description != description {
			t.Errorf("description %q read back as %q", description, pf.Description)
		}
		if len(pf.Tags) != 2 || pf.Tags[0] != "a: b" || pf.Tags[1] != "true" {
			t.Errorf("%q: tags read back as %q", description, pf.Tags)
		}
	}
}
