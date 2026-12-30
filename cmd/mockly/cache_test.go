package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// cacheFixture caches team/api 1.0.0 and 1.1.0 and team/other 1.0.0.
func cacheFixture(t *testing.T) *packFixture {
	t.Helper()
	f := newPackFixture(t, "protocols:\n  http:\n    enabled: true\n    port: 9999\n")
	for _, nameTag := range []string{"team/api:1.0.0", "team/api:1.1.0", "team/other:1.0.0"} {
		f.publish(nameTag, "/x")
		f.mustRun(fetchCmd, f.host+"/"+nameTag)
	}
	return f
}

func cachedEntry(t *testing.T, name, tag string) pack.CacheEntry {
	t.Helper()
	entries, err := pack.ListCached()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == name && e.Tag() == tag {
			return e
		}
	}
	t.Fatalf("%s:%s is not cached", name, tag)
	return pack.CacheEntry{}
}

func TestCacheList(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	if out, err := runOut(t, cacheCmd, "list"); err != nil || !strings.Contains(out, "empty") {
		t.Fatalf("empty cache: %q, %v", out, err)
	}

	cacheFixture(t)
	api := cachedEntry(t, "team/api", "1.0.0")
	out, err := runOut(t, cacheCmd, "list")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"PACK", "team/api", "team/other", api.Integrity, "KiB", "3 pack(s)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// Sorted by name, newest version first.
	lines := strings.Split(out, "\n")
	if len(lines) < 4 || !strings.HasPrefix(lines[1], "team/api ") || !strings.Contains(lines[1], " 1.1.0 ") ||
		!strings.Contains(lines[2], " 1.0.0 ") || !strings.HasPrefix(lines[3], "team/other ") {
		t.Errorf("not sorted:\n%s", out)
	}

	out, err = runOut(t, cacheCmd, "list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var list []cacheListEntry
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if len(list) != 3 || list[0].Pack != "team/api" || list[0].Version != "1.1.0" || !list[0].Usable || list[0].Size <= 0 {
		t.Fatalf("list --json: %+v", list)
	}
}

func TestCacheVerify(t *testing.T) {
	cacheFixture(t)
	if out, err := runOut(t, cacheCmd, "verify"); err != nil || !strings.Contains(out, "3 cached pack(s): all intact") {
		t.Fatalf("intact cache: %q, %v", out, err)
	}

	// Edit a cached file, and leave a directory that isn't a usable entry.
	edited := cachedEntry(t, "team/api", "1.0.0")
	writeTestFile(t, filepath.Join(edited.Dir, "content", "mockly.yaml"), "protocols: {}\n")
	root, err := pack.PacksRoot()
	if err != nil {
		t.Fatal(err)
	}
	junk := filepath.Join(root, strings.Repeat("ab", 32))
	if err := os.Mkdir(junk, 0o755); err != nil {
		t.Fatal(err)
	}

	out, err := runOut(t, cacheCmd, "verify")
	if err == nil || !strings.Contains(err.Error(), "2 of 4") {
		t.Fatalf("err = %v, want 2 of 4 corrupt", err)
	}
	if !strings.Contains(out, "corrupt  team/api:1.0.0 ("+edited.Integrity+")") || !strings.Contains(out, "does not match the tarball") ||
		!strings.Contains(out, "corrupt  sha256-"+strings.Repeat("ab", 32)) {
		t.Fatalf("verify output:\n%s", out)
	}
	if _, err := os.Stat(edited.Dir); err != nil {
		t.Fatal("verify without --remove removed an entry")
	}

	out, err = runOut(t, cacheCmd, "verify", "--remove")
	if err != nil || !strings.Contains(out, "removed 2 corrupt") {
		t.Fatalf("verify --remove: %q, %v", out, err)
	}
	for _, dir := range []string{edited.Dir, junk} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("%s is still there (stat err = %v)", dir, err)
		}
	}
	if out, err := runOut(t, cacheCmd, "verify"); err != nil || !strings.Contains(out, "2 cached pack(s): all intact") {
		t.Fatalf("after --remove: %q, %v", out, err)
	}
}

func TestCacheCleanRef(t *testing.T) {
	f := cacheFixture(t)
	other := cachedEntry(t, "team/other", "1.0.0")
	// A build-store tarball of team/api, and one of the same name on another
	// registry, which a ref with this host does not name. (Hosts without a
	// port: the build store is keyed by host, and Windows paths have no ':'.)
	build := func(host, tag string) string {
		ref, err := pack.ParseReference(host + "/team/api:" + tag)
		if err != nil {
			t.Fatal(err)
		}
		path, err := pack.BuildStorePath(ref)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, path, "tarball")
		return path
	}
	mine, elsewhere := build("reg.example", "1.1.0"), build("other.example", "1.1.0")

	out, err := runOut(t, cacheCmd, "clean", f.host+"/team/api:~1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Removed team/api 1.0.0") || strings.Contains(out, "1.1.0") {
		t.Fatalf("clean ~1.0.0:\n%s", out)
	}
	cachedEntry(t, "team/api", "1.1.0")

	out, err = runOut(t, cacheCmd, "clean", "reg.example/team/api", f.host+"/team/api:1.1.0")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Removed team/api 1.1.0") || !strings.Contains(out, "Removed build reg.example/team/api:1.1.0") || strings.Count(out, "Removed team/api 1.1.0") != 1 {
		t.Fatalf("clean team/api:\n%s", out)
	}
	if _, err := os.Stat(mine); !os.IsNotExist(err) {
		t.Fatalf("the build-store tarball is still there (stat err = %v)", err)
	}
	if _, err := os.Stat(elsewhere); err != nil {
		t.Fatalf("a build for another registry was removed: %v", err)
	}
	if _, err := os.Stat(other.Dir); err != nil {
		t.Fatalf("team/other was removed: %v", err)
	}

	if out, err := runOut(t, cacheCmd, "clean", f.host+"/team/api"); err != nil || !strings.Contains(out, "Nothing cached for") {
		t.Fatalf("clean of nothing: %q, %v", out, err)
	}
	if _, err := runOut(t, cacheCmd, "clean", "not a ref"); err == nil {
		t.Fatal("a malformed ref was accepted")
	}
}
