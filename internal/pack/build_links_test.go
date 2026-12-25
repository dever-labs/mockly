package pack_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// symlink creates a symbolic link, or skips the test — saying why — where
// the platform (or the account) can't.
func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("SKIPPED: this test needs symbolic links, which can't be created here (%v); the symlink rules of Build are not covered by it on this platform", err)
	}
}

// linkedSource is a pack source directory next to a directory of secrets
// that no build of the pack may ever read.
func linkedSource(t *testing.T, include string) (src, outside string) {
	t.Helper()
	base := t.TempDir()
	src, outside = filepath.Join(base, "pack"), filepath.Join(base, "outside")
	writeFile(t, filepath.Join(src, "pack.yaml"), "include:\n"+include)
	writeFile(t, filepath.Join(src, "mockly.yaml"), sampleEntrypoint)
	writeFile(t, filepath.Join(src, "bodies", "ok.json"), `{"ok":true}`)
	writeFile(t, filepath.Join(outside, "secretdir", "id_rsa"), "PRIVATE KEY")
	writeFile(t, filepath.Join(outside, "passwd"), "root:x:0:0")
	return src, outside
}

// buildBoth runs Build as a dry run and for real, requiring both to agree on
// the outcome, and returns the tarball's files (nil when it failed).
func buildBoth(t *testing.T, src string) (map[string][]byte, error) {
	t.Helper()
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	out := filepath.Join(t.TempDir(), "p.tar.gz")
	_, dryErr := pack.Build(src, ref, pack.BuildOptions{DryRun: true})
	res, err := pack.Build(src, ref, pack.BuildOptions{OutputPath: out})
	if (dryErr == nil) != (err == nil) {
		t.Fatalf("dry run: %v; build: %v", dryErr, err)
	}
	if err != nil {
		if _, serr := os.Stat(out); serr == nil {
			t.Error("a failed build left a tarball behind")
		}
		return nil, err
	}
	return readTarball(t, res.TarballPath), nil
}

// TestBuildNeverLeavesTheSourceDirectory is the regression test for Build
// following symbolic links out of the pack directory: "bodies/dl ->
// ../../outside/secretdir" bundled id_rsa, and "f/pw -> /etc/passwd" bundled
// the password file — whatever a checked-out repository pointed at ended up
// in a published pack.
func TestBuildNeverLeavesTheSourceDirectory(t *testing.T) {
	for name, tc := range map[string]struct {
		include string
		link    string // relative to the source directory
		target  func(outside string) string
	}{
		"directory link, recursive glob":   {"  - bodies/**\n", "bodies/dl", func(o string) string { return filepath.Join("..", "..", "outside", "secretdir") }},
		"directory link, named in pattern": {"  - bodies/dl/*\n", "bodies/dl", func(o string) string { return filepath.Join("..", "..", "outside", "secretdir") }},
		"directory link, everything":       {"  - \"**\"\n", "bodies/dl", func(o string) string { return filepath.Join(o, "secretdir") }},
		"file link, absolute":              {"  - f/pw\n", "f/pw", func(o string) string { return filepath.Join(o, "passwd") }},
		"file link, relative":              {"  - f/*\n", "f/pw", func(o string) string { return filepath.Join("..", "..", "outside", "passwd") }},
		"file link, recursive glob":        {"  - \"**/*\"\n", "f/pw", func(o string) string { return filepath.Join(o, "passwd") }},
		"link to the parent directory":     {"  - up/outside/passwd\n", "up", func(o string) string { return ".." }},
		"chain ending outside":             {"  - f/pw\n", "f/pw", func(o string) string { return "hop" }},
	} {
		t.Run(name, func(t *testing.T) {
			src, outside := linkedSource(t, tc.include)
			symlink(t, tc.target(outside), filepath.Join(src, filepath.FromSlash(tc.link)))
			if name == "chain ending outside" {
				symlink(t, filepath.Join(outside, "passwd"), filepath.Join(src, "f", "hop"))
			}
			files, err := buildBoth(t, src)
			if err == nil {
				t.Fatalf("built a pack of %v", keys(files))
			}
			if !strings.Contains(err.Error(), `"`+tc.link+`" is a symbolic link to`) || !strings.Contains(err.Error(), "outside the pack directory") {
				t.Fatalf("err = %v, want it to name the link %q as leaving the pack directory", err, tc.link)
			}
		})
	}

	t.Run("sibling directory with the pack directory's name as a prefix", func(t *testing.T) {
		// ".../pack-secrets" starts with ".../pack" and is not inside it.
		src, _ := linkedSource(t, "  - f/key\n")
		writeFile(t, src+"-secrets/key", "PRIVATE KEY")
		symlink(t, filepath.Join("..", "..", "pack-secrets", "key"), filepath.Join(src, "f", "key"))
		if _, err := buildBoth(t, src); err == nil || !strings.Contains(err.Error(), `"f/key" is a symbolic link to`) || !strings.Contains(err.Error(), "outside the pack directory") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("entrypoint", func(t *testing.T) {
		src, outside := linkedSource(t, "  - bodies/*\n")
		writeFile(t, filepath.Join(outside, "mockly.yaml"), sampleEntrypoint)
		if err := os.Remove(filepath.Join(src, "mockly.yaml")); err != nil {
			t.Fatal(err)
		}
		symlink(t, filepath.Join(outside, "mockly.yaml"), filepath.Join(src, "mockly.yaml"))
		_, err := buildBoth(t, src)
		if err == nil || !strings.Contains(err.Error(), `entrypoint "mockly.yaml"`) || !strings.Contains(err.Error(), "outside the pack directory") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("entrypoint path leaving the directory", func(t *testing.T) {
		src, outside := linkedSource(t, "  - bodies/*\n")
		writeFile(t, filepath.Join(outside, "mockly.yaml"), sampleEntrypoint)
		writeFile(t, filepath.Join(src, "pack.yaml"), "entrypoint: ../outside/mockly.yaml\n")
		if _, err := buildBoth(t, src); err == nil || !strings.Contains(err.Error(), "must stay within the pack directory") {
			t.Fatalf("err = %v", err)
		}
	})
}

// TestBuildWildcardsDoNotWalkLinkedDirectories: a wildcard never descends
// into a linked directory, wherever it points — so nothing under it is
// bundled, and a link to "/" or to a parent directory is not walked.
func TestBuildWildcardsDoNotWalkLinkedDirectories(t *testing.T) {
	src, outside := linkedSource(t, "  - bodies/*/*\n  - bodies/*.json\n")
	symlink(t, filepath.Join(outside, "secretdir"), filepath.Join(src, "bodies", "dl"))
	if _, err := buildBoth(t, src); err == nil || !strings.Contains(err.Error(), `include glob "bodies/*/*" matched no files`) {
		t.Fatalf("err = %v, want the glob to match nothing (the link is not walked)", err)
	}

	src, _ = linkedSource(t, "  - \"*/**/*.json\"\n")
	symlink(t, string(filepath.Separator), filepath.Join(src, "bodies", "root"))
	symlink(t, "..", filepath.Join(src, "bodies", "up"))
	start := time.Now()
	files, err := buildBoth(t, src)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 5 || files["bodies/ok.json"] == nil { // the 3 metadata files, the entrypoint, ok.json
		t.Fatalf("bundled %v", keys(files))
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("took %s: the whole filesystem was walked through the link to /", took)
	}
}

// TestBuildBundlesInTreeLinksAsFiles: a link that stays inside the pack
// directory is not an escape. A file link becomes a regular file with the
// target's content; a directory link is not walked by wildcards, but can be
// named.
func TestBuildBundlesInTreeLinksAsFiles(t *testing.T) {
	src, _ := linkedSource(t, "  - bodies/**\n  - shared/linked/*.json\n")
	writeFile(t, filepath.Join(src, "real", "data.json"), `{"real":1}`)
	writeFile(t, filepath.Join(src, "real", "deep", "more.json"), `{"more":1}`)
	symlink(t, filepath.Join("..", "real", "data.json"), filepath.Join(src, "bodies", "alias.json")) // a file, by link
	symlink(t, filepath.Join("..", "real"), filepath.Join(src, "bodies", "realdir"))                 // a directory, reached by "**"
	symlink(t, filepath.Join("..", "real"), filepath.Join(src, "shared", "linked"))                  // a directory, named in a pattern
	symlink(t, "alias.json", filepath.Join(src, "bodies", "alias2.json"))                            // a chain, all in the tree
	symlink(t, "..", filepath.Join(src, "bodies", "loop"))                                           // a loop back up the tree

	files, err := buildBoth(t, src)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"mockly.yaml":             sampleEntrypoint,
		"bodies/ok.json":          `{"ok":true}`,
		"bodies/alias.json":       `{"real":1}`,
		"bodies/alias2.json":      `{"real":1}`,
		"shared/linked/data.json": `{"real":1}`,
	}
	for name, content := range want {
		if string(files[name]) != content {
			t.Errorf("%s = %q, want %q", name, files[name], content)
		}
	}
	for name := range files {
		if _, ok := want[name]; !ok && name != "manifest.json" && name != "info.json" && name != "CHECKSUMS.sha256" {
			t.Errorf("unexpected file %q in the pack (wildcards must not walk linked directories)", name)
		}
	}
	// And what was built holds no links: it is a valid pack of regular files.
	if _, err := pack.Build(src, mustRef(t, "reg.example/team/api:1.0.0"), pack.BuildOptions{OutputPath: filepath.Join(t.TempDir(), "p.tar.gz")}); err != nil {
		t.Fatal(err)
	}
}

// TestBuildValidatesItsOwnOutput: whatever ends up on disk is read back
// through the validation a registry and a client apply; a tarball that does
// not pass is an error and is not left behind.
func TestBuildValidatesItsOwnOutput(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	for name, damage := range map[string]func(path string) error{
		"truncated":       func(path string) error { return os.Truncate(path, 100) },
		"another tarball": func(path string) error { return os.WriteFile(path, craftTarball(t, validEntries()), 0o644) },
		"flipped byte": func(path string) error {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			data[len(data)/2] ^= 0xff
			return os.WriteFile(path, data, 0o644)
		},
	} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "p.tar.gz")
			restore := pack.SetBuildOutputHook(func(path string) {
				if err := damage(path); err != nil {
					t.Error(err)
				}
			})
			defer restore()
			_, err := pack.Build(sampleSource(t), ref, pack.BuildOptions{OutputPath: out})
			if err == nil || !strings.Contains(err.Error(), "the built tarball is not a valid pack") {
				t.Fatalf("err = %v, want the built tarball refused", err)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("the unusable tarball was left at %s (stat: %v)", out, err)
			}
		})
	}
}

// TestBuildDetectsFilesChangingUnderIt: a source file is read twice (once
// for its checksum, once into the tarball); the two reads must agree in
// size and in content, or the pack's CHECKSUMS.sha256 would not describe it.
func TestBuildDetectsFilesChangingUnderIt(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	for name, tc := range map[string]struct{ after, want string }{
		"grew":                     {`{"a":1}   `, "changed while it was being packed (its size is no longer 7 bytes)"},
		"shrank":                   {`{}`, "changed while it was being packed (its size is no longer 7 bytes)"},
		"same size, other content": {`{"a":2}`, "changed while it was being packed (same size, other content)"},
	} {
		t.Run(name, func(t *testing.T) {
			src := sampleSource(t)
			victim := filepath.Join(src, "fixtures", "a.json")
			restore := pack.SetChecksumsHook(func() {
				if err := os.WriteFile(victim, []byte(tc.after), 0o644); err != nil {
					t.Error(err)
				}
			})
			defer restore()
			out := filepath.Join(t.TempDir(), "p.tar.gz")
			_, err := pack.Build(src, ref, pack.BuildOptions{OutputPath: out})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "fixtures/a.json") {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatal("the unusable tarball was left behind")
			}
		})
	}
}
