package pack_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestBuildAndSymlinks is the regression test for `mockly pack` and `mockly
// publish <dir>` following symbolic links out of the pack directory and
// bundling whatever they reached.
func TestBuildAndSymlinks(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "id_rsa"), "-----BEGIN OPENSSH PRIVATE KEY-----\nsecret\n")
	writeFile(t, filepath.Join(outside, "fixtures", "data.json"), `{"outside": true}`)
	newSource := func() string {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "mockly.yaml"), "protocols:\n  http:\n    enabled: true\n    port: 8080\n")
		writeFile(t, filepath.Join(dir, "real", "data.json"), `{"inside": true}`)
		return dir
	}
	link := func(t *testing.T, target, name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, name); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	build := func(dir string) (*pack.BuildResult, error) {
		return pack.Build(dir, ref, pack.BuildOptions{OutputPath: filepath.Join(t.TempDir(), "p.tar.gz")})
	}

	for name, arrange := range map[string]func(t *testing.T, dir string) string{
		"a file that is a link out of the pack": func(t *testing.T, dir string) string {
			link(t, filepath.Join(outside, "id_rsa"), filepath.Join(dir, "fixtures", "key.pem"))
			return "include: [fixtures/key.pem]\n"
		},
		"a relative link out of the pack": func(t *testing.T, dir string) string {
			rel, err := filepath.Rel(filepath.Join(dir, "fixtures"), filepath.Join(outside, "id_rsa"))
			if err != nil {
				t.Fatal(err)
			}
			link(t, rel, filepath.Join(dir, "fixtures", "key.pem"))
			return "include: [fixtures/key.pem]\n"
		},
		"a file under a linked directory": func(t *testing.T, dir string) string {
			link(t, filepath.Join(outside, "fixtures"), filepath.Join(dir, "fixtures"))
			return "include: [fixtures/data.json]\n"
		},
		"a glob that reaches a link": func(t *testing.T, dir string) string {
			link(t, filepath.Join(outside, "id_rsa"), filepath.Join(dir, "fixtures", "key.pem"))
			writeFile(t, filepath.Join(dir, "fixtures", "ok.json"), "{}")
			return "include: [\"fixtures/*\"]\n"
		},
		"an entrypoint that is a link out of the pack": func(t *testing.T, dir string) string {
			writeFile(t, filepath.Join(outside, "mockly.yaml"), "protocols:\n  http:\n    enabled: true\n    port: 8080\n")
			if err := os.Remove(filepath.Join(dir, "mockly.yaml")); err != nil {
				t.Fatal(err)
			}
			link(t, filepath.Join(outside, "mockly.yaml"), filepath.Join(dir, "mockly.yaml"))
			return ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := newSource()
			writeFile(t, filepath.Join(dir, "pack.yaml"), "description: d\n"+arrange(t, dir))
			res, err := build(dir)
			if err == nil {
				data, _ := os.ReadFile(res.TarballPath)
				t.Fatalf("the pack was built (%d bytes) with a link leading out of it", len(data))
			}
			if !strings.Contains(err.Error(), "outside the pack directory") {
				t.Fatalf("err = %v, want one saying the link leads outside the pack directory", err)
			}
		})
	}

	// A link that stays inside the pack is bundled as the file it names.
	t.Run("a link inside the pack", func(t *testing.T) {
		dir := newSource()
		link(t, filepath.Join("..", "real", "data.json"), filepath.Join(dir, "fixtures", "alias.json"))
		writeFile(t, filepath.Join(dir, "pack.yaml"), "description: d\ninclude: [fixtures/alias.json]\n")
		res, err := build(dir)
		if err != nil {
			t.Fatalf("a link to a file inside the pack: %v", err)
		}
		info, err := pack.InspectArchiveFile(res.TarballPath)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, f := range info.Files {
			if f.Name == "fixtures/alias.json" {
				found = true
			}
		}
		if !found {
			t.Fatalf("the linked file is not in the pack: %+v", info.Files)
		}
		// As a regular file with the target's content: extract and look.
		t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
		cached, err := pack.StoreCachedFile(info.Integrity(), res.TarballPath)
		if err != nil {
			t.Fatal(err)
		}
		extracted := filepath.Join(cached.Dir, "fixtures", "alias.json")
		if fi, err := os.Lstat(extracted); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("the bundled link is not a regular file: %v, %v", fi, err)
		}
		if got := mustRead(t, extracted); got != `{"inside": true}` {
			t.Fatalf("the bundled link holds %q", got)
		}
	})
}

// TestBuildRefusesADirectorySwappedForALinkAfterItWasResolved is the
// regression test for the window between resolving a source file (which
// vets every symbolic link on its way) and opening it: a directory swapped
// for a link out of the pack in that window had the file outside bundled.
func TestBuildRefusesADirectorySwappedForALinkAfterItWasResolved(t *testing.T) {
	src := sampleSource(t)
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "a.json"), `{"secret":"outside the pack"}`)
	writeFile(t, filepath.Join(outside, "nested", "b.json"), `{"secret":"outside the pack"}`)
	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.Symlink(outside, probe); err != nil {
		t.Skipf("SKIPPED: symlinks unavailable: %v", err)
	}
	swapped := false
	defer pack.SetOpenSourceHook(func(name string) {
		if name != "fixtures/a.json" || swapped {
			return
		}
		swapped = true
		fixtures := filepath.Join(src, "fixtures")
		if err := os.Rename(fixtures, fixtures+".orig"); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(outside, fixtures); err != nil {
			t.Error(err)
		}
	})()
	out := filepath.Join(t.TempDir(), "p.tar.gz")
	res, err := pack.Build(src, mustRef(t, "reg.example/team/api:1.0.0"), pack.BuildOptions{OutputPath: out})
	if !swapped {
		t.Fatal("fixture: the hook never ran")
	}
	if err == nil {
		data, _ := os.ReadFile(res.TarballPath)
		a, _ := pack.ReadArchive(data)
		t.Fatalf("the build succeeded; it bundled fixtures/a.json = %q", a.Files["fixtures/a.json"])
	}
	if !strings.Contains(err.Error(), "fixtures/a.json") || !strings.Contains(err.Error(), "changed while it was being packed") {
		t.Errorf("err = %v, want it to name the file that changed", err)
	}
	if _, serr := os.Stat(out); !os.IsNotExist(serr) {
		t.Fatalf("a tarball was written (stat: %v)", serr)
	}
}

// TestBuildRefusesADirectorySwappedForAnInTreeLink: the same window, with
// the link pointing inside the pack, so resolving the name again succeeds —
// at another real path. Opening followed the link, and so does a check of
// the path alone, so only comparing the real paths sees that the bundled
// file is not the one that was resolved.
func TestBuildRefusesADirectorySwappedForAnInTreeLink(t *testing.T) {
	src := sampleSource(t)
	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.Symlink(src, probe); err != nil {
		t.Skipf("SKIPPED: symlinks unavailable: %v", err)
	}
	swapped := false
	defer pack.SetOpenSourceHook(func(name string) {
		if name != "fixtures/a.json" || swapped {
			return
		}
		swapped = true
		writeFile(t, filepath.Join(src, "decoy", "a.json"), `{"a":"decoy"}`)
		writeFile(t, filepath.Join(src, "decoy", "nested", "b.json"), `{"b":2}`)
		fixtures := filepath.Join(src, "fixtures")
		if err := os.Rename(fixtures, fixtures+".orig"); err != nil {
			t.Error(err)
		}
		if err := os.Symlink("decoy", fixtures); err != nil {
			t.Error(err)
		}
	})()
	res, err := pack.Build(src, mustRef(t, "reg.example/team/api:1.0.0"), pack.BuildOptions{OutputPath: filepath.Join(t.TempDir(), "p.tar.gz")})
	if !swapped {
		t.Fatal("fixture: the hook never ran")
	}
	if err == nil {
		data, _ := os.ReadFile(res.TarballPath)
		a, _ := pack.ReadArchive(data)
		t.Fatalf("the build succeeded; it bundled fixtures/a.json = %q", a.Files["fixtures/a.json"])
	}
	if !strings.Contains(err.Error(), "fixtures/a.json") || !strings.Contains(err.Error(), "now resolves to") {
		t.Errorf("err = %v, want it to say fixtures/a.json now resolves elsewhere", err)
	}
}

// TestBuildRefusesAFileReplacedAfterItWasOpened: a file renamed over the
// source file once it is open leaves the name resolving to the same path,
// but what was opened is no longer the file there.
func TestBuildRefusesAFileReplacedAfterItWasOpened(t *testing.T) {
	src := sampleSource(t)
	var replaceErr error
	replaced := false
	defer pack.SetOpenedSourceHook(func(name string) {
		if name != "fixtures/a.json" || replaced {
			return
		}
		replaced = true
		other := filepath.Join(src, "other.json")
		if replaceErr = os.WriteFile(other, []byte(`{"a":2}`), 0o644); replaceErr == nil {
			replaceErr = os.Rename(other, filepath.Join(src, "fixtures", "a.json"))
		}
	})()
	_, err := pack.Build(src, mustRef(t, "reg.example/team/api:1.0.0"), pack.BuildOptions{OutputPath: filepath.Join(t.TempDir(), "p.tar.gz")})
	if !replaced {
		t.Fatal("fixture: the hook never ran")
	}
	if replaceErr != nil {
		t.Skipf("SKIPPED: an open file can't be replaced here: %v", replaceErr)
	}
	if err == nil {
		t.Fatal("the build succeeded")
	}
	if !strings.Contains(err.Error(), "fixtures/a.json") || !strings.Contains(err.Error(), "no longer the one at its path") {
		t.Errorf("err = %v, want it to say the opened file is no longer the one at its path", err)
	}
}
