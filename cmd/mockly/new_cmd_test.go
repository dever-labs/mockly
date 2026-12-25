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
	for name, tc := range map[string]struct {
		existing []string
		args     []string
	}{
		// On its own an existing mockly.yaml is wrapped, not refused (see
		// TestNewWrapsExistingConfig) — unless the command has an entrypoint
		// of its own to put there.
		"mockly.yaml only, from a preset": {[]string{"mockly.yaml"}, []string{"--from-preset", "keycloak"}},
		"pack.yaml only":                  {[]string{"pack.yaml"}, nil},
		"both":                            {[]string{"pack.yaml", "mockly.yaml"}, nil},
	} {
		existing := tc.existing
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range existing {
				writeTestFile(t, filepath.Join(dir, f), mine)
			}
			var err error
			captureOutput(t, func() { err = execCmd(newCmd, append([]string{dir}, tc.args...)...) })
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

// TestNewWrapsExistingConfig: a directory that has a mockly.yaml and no
// pack.yaml is turned into a pack by writing pack.yaml only. (It is the
// regression test for that flow being refused outright; before that, it
// "worked" by overwriting the config with the stub.)
func TestNewWrapsExistingConfig(t *testing.T) {
	dir := t.TempDir()
	mine := "# my mocks, hours of work\n" + testHTTP("8080", "mine GET /mine")
	configPath, packPath := filepath.Join(dir, "mockly.yaml"), filepath.Join(dir, "pack.yaml")
	writeTestFile(t, configPath, mine)

	var err error
	stdout, _ := captureOutput(t, func() { err = execCmd(newCmd, dir) })
	if err != nil {
		t.Fatalf("wrapping an existing mockly.yaml: %v", err)
	}
	if got := readFile(t, configPath); got != mine {
		t.Fatalf("mockly.yaml was changed: %q", got)
	}
	if got := readFile(t, packPath); !strings.Contains(got, "include:") {
		t.Fatalf("pack.yaml = %q", got)
	}
	for _, want := range []string{"Turned the existing mockly.yaml", "pack.yaml (new)", "mockly.yaml (existing, left unchanged)"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout = %q, want it to say %q", stdout, want)
		}
	}
	if strings.Contains(stdout, "Scaffolded") {
		t.Errorf("stdout = %q: it reads as if mockly.yaml had been scaffolded", stdout)
	}
	// The wrapped config is the pack: it builds, with the user's mock in it.
	captureOutput(t, func() { err = execCmd(packCmd, dir, "-t", "reg.example/team/mine:1.0.0", "--dry-run") })
	if err != nil {
		t.Fatalf("the wrapped config does not build: %v", err)
	}

	// Once: now there is a pack.yaml, and it is not overwritten.
	wrapped := readFile(t, packPath)
	captureOutput(t, func() { err = execCmd(newCmd, dir) })
	if err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("second run: err = %v, want a refusal", err)
	}
	if readFile(t, packPath) != wrapped || readFile(t, configPath) != mine {
		t.Fatal("the refused second run changed a file")
	}

	// Only a regular file is a config to wrap: a directory of that name is
	// refused like anything else in the way, and nothing is written.
	odd := t.TempDir()
	if err := os.Mkdir(filepath.Join(odd, "mockly.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	captureOutput(t, func() { err = execCmd(newCmd, odd) })
	if err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("mockly.yaml is a directory: err = %v, want a refusal", err)
	}
	if _, statErr := os.Lstat(filepath.Join(odd, "pack.yaml")); !os.IsNotExist(statErr) {
		t.Fatalf("pack.yaml was written around a directory (stat err = %v)", statErr)
	}
}

// TestNewNeverWritesThroughASymlink is the regression test for `mockly new
// --force` following a symlinked pack.yaml / mockly.yaml and overwriting the
// file it points to.
func TestNewNeverWritesThroughASymlink(t *testing.T) {
	precious := "do not touch\n"
	for _, name := range []string{"pack.yaml", "mockly.yaml"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(t.TempDir(), "elsewhere.txt")
			writeTestFile(t, target, precious)
			link := filepath.Join(dir, name)
			if err := os.Symlink(target, link); err != nil {
				t.Skipf("cannot create a symlink here: %v", err)
			}

			// Without --force the link is in the way, like any file — also
			// a mockly.yaml link, which is not a config to wrap.
			var err error
			captureOutput(t, func() { err = execCmd(newCmd, dir) })
			if err == nil || !strings.Contains(err.Error(), "refusing to overwrite") || !strings.Contains(err.Error(), link) {
				t.Fatalf("without --force: err = %v, want a refusal naming %s", err, link)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 1 {
				t.Fatalf("the refused run left %d entries in the directory, want the link alone", len(entries))
			}

			// With --force the link itself is replaced by the new file.
			captureOutput(t, func() { err = execCmd(newCmd, dir, "--force") })
			if err != nil {
				t.Fatalf("--force: %v", err)
			}
			if got := readFile(t, target); got != precious {
				t.Fatalf("--force wrote through the symlink: its target is now %q", got)
			}
			info, err := os.Lstat(link)
			if err != nil || !info.Mode().IsRegular() {
				t.Fatalf("%s after --force: info = %v, err = %v, want a regular file", name, info, err)
			}
			if got := readFile(t, link); got == precious || got == "" {
				t.Fatalf("%s after --force = %q, want the scaffold", name, got)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 2 {
				t.Fatalf("--force left %d entries in the directory, want pack.yaml and mockly.yaml only", len(entries))
			}
		})
	}

	// A dangling link is not followed either: its target is not created.
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "not-there.yaml")
	if err := os.Symlink(target, filepath.Join(dir, "pack.yaml")); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	for _, args := range [][]string{{dir}, {dir, "--force"}} {
		captureOutput(t, func() { _ = execCmd(newCmd, args...) })
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Fatalf("%v created the dangling link's target (stat err = %v)", args[1:], err)
		}
	}
}

// TestNewCleansUpAfterAFailure is the regression test for a failed `mockly
// new` leaving things behind: an empty directory for an unknown
// --from-preset, a pack.yaml without its mockly.yaml.
func TestNewCleansUpAfterAFailure(t *testing.T) {
	// An unknown preset: nothing is created, not even the directory (or its
	// parents).
	root := t.TempDir()
	var err error
	captureOutput(t, func() { err = execCmd(newCmd, filepath.Join(root, "a", "b"), "--from-preset", "no-such-preset") })
	if err == nil || !strings.Contains(err.Error(), "no-such-preset") {
		t.Fatalf("err = %v, want the unknown preset reported", err)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatalf("a failed --from-preset left %q behind", entries[0].Name())
	}

	// A failure half-way (mockly.yaml cannot be replaced: it is a
	// directory): the pack.yaml written before it is taken back, and what
	// was there before stays.
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "mockly.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "mockly.yaml", "keep.txt"), "keep")
	writeTestFile(t, filepath.Join(dir, "notes.txt"), "keep")
	captureOutput(t, func() { err = execCmd(newCmd, dir, "--force") })
	if err == nil || !strings.Contains(err.Error(), "writing mockly.yaml") {
		t.Fatalf("err = %v, want the failure to write mockly.yaml", err)
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != "mockly.yaml notes.txt" {
		t.Fatalf("after the failed run the directory holds %v, want only what was there before", names)
	}
	if readFile(t, filepath.Join(dir, "mockly.yaml", "keep.txt")) != "keep" {
		t.Fatal("the failed run touched what was there before")
	}
}

// TestScaffolderUndoRemovesOnlyWhatItCreated covers the part of the cleanup
// a command-level test cannot reach portably: directories.
func TestScaffolderUndoRemovesOnlyWhatItCreated(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "mine.txt"), "mine")
	if err := os.Mkdir(filepath.Join(root, "had"), 0o755); err != nil {
		t.Fatal(err)
	}

	s := &scaffolder{}
	dir := filepath.Join(root, "had", "a", "b")
	if err := s.mkdirAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := s.write(filepath.Join(dir, "pack.yaml"), []byte("x")); err != nil {
		t.Fatal(err)
	}
	// Somebody else's file, appearing in a directory this run made.
	writeTestFile(t, filepath.Join(root, "had", "a", "theirs.txt"), "theirs")
	s.undo()

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the created directory %s is still there (stat err = %v)", dir, err)
	}
	if got := readFile(t, filepath.Join(root, "had", "a", "theirs.txt")); got != "theirs" {
		t.Errorf("undo removed a file it did not create")
	}
	if got := readFile(t, filepath.Join(root, "mine.txt")); got != "mine" {
		t.Errorf("undo removed a file it did not create")
	}

	// A directory that was already there is never removed, even when empty.
	s = &scaffolder{}
	empty := filepath.Join(root, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.mkdirAll(empty); err != nil {
		t.Fatal(err)
	}
	s.undo()
	if _, err := os.Stat(empty); err != nil {
		t.Errorf("undo removed a directory that existed before: %v", err)
	}

	// write refuses a name that is taken unless forced, and a forced write
	// of an existing file is not "created" (undo leaves it).
	taken := filepath.Join(root, "mine.txt")
	if err := s.write(taken, []byte("new")); err == nil {
		t.Error("write replaced an existing file without force")
	}
	s = &scaffolder{force: true}
	if err := s.write(taken, []byte("new")); err != nil {
		t.Fatal(err)
	}
	s.undo()
	if got := readFile(t, taken); got != "new" {
		t.Errorf("after a forced write and undo the file is %q, want the new content kept", got)
	}
}

// TestScaffolderForceReplacingADanglingLinkIsNotCreating: --force replacing
// a dangling symlink replaces something that was there, which a later
// failure must not remove (undo removes only what the run created).
func TestScaffolderForceReplacingADanglingLinkIsNotCreating(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pack.yaml")
	if err := os.Symlink(filepath.Join(t.TempDir(), "not-there"), path); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	s := &scaffolder{force: true}
	if err := s.write(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	s.undo()
	if got := readFile(t, path); got != "new" {
		t.Fatalf("after undo pack.yaml = %q: undo removed the file that --force put in place of the link", got)
	}
}
