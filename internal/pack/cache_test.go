package pack_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// cacheFixture returns a valid tarball, its integrity string and the cache
// entry directory it belongs in (<cache>/packs/<sha256>), under a fresh
// MOCKLY_CACHE_DIR.
func cacheFixture(t *testing.T) (tarball []byte, integrity, dir string) {
	t.Helper()
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	tarball = buildTarball(t, mustRef(t, "reg.example/team/api:1.0.0"), "one")
	integrity = pack.DigestBytes(tarball)
	dir, err := pack.PackCacheDir(strings.TrimPrefix(integrity, "sha256-"))
	if err != nil {
		t.Fatal(err)
	}
	return tarball, integrity, dir
}

// packsRootEntries lists what is in <cache>/packs.
func packsRootEntries(t *testing.T) []string {
	t.Helper()
	root, err := pack.PacksRoot()
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(root)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestStoreCachedRoundTrip(t *testing.T) {
	tarball, integrity, dir := cacheFixture(t)
	if got, err := pack.LoadCached(integrity); err != nil || got != nil {
		t.Fatalf("empty cache: LoadCached = %v, %v", got, err)
	}
	stored, err := pack.StoreCached(integrity, tarball)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Dir != filepath.Join(dir, "content") || stored.Integrity() != integrity || !strings.Contains(entrypointBody(t, stored), "one") {
		t.Fatalf("stored = %+v", stored)
	}
	// The verified tarball is kept next to the extracted files.
	if stored.TarballPath() != filepath.Join(dir, "pack.tar.gz") {
		t.Fatalf("TarballPath = %s", stored.TarballPath())
	}
	if kept, err := os.ReadFile(stored.TarballPath()); err != nil || !bytes.Equal(kept, tarball) {
		t.Fatalf("kept tarball differs from the one stored (err %v)", err)
	}
	// The bundled metadata is extracted verbatim alongside the sources.
	for _, f := range []string{"manifest.json", "info.json", "CHECKSUMS.sha256", "mockly.yaml"} {
		if _, err := os.Stat(filepath.Join(stored.Dir, f)); err != nil {
			t.Errorf("content/%s: %v", f, err)
		}
	}
	loaded, err := pack.LoadCached(integrity)
	if err != nil || loaded == nil || loaded.Manifest.Name != "team/api" || loaded.Dir != stored.Dir {
		t.Fatalf("LoadCached = %+v, %v", loaded, err)
	}
	if err := loaded.Verify(); err != nil {
		t.Fatalf("Verify of a fresh entry: %v", err)
	}
	// Nothing temporary is left beside it.
	if got := packsRootEntries(t); len(got) != 1 {
		t.Fatalf("cache holds %v, want just the pack", got)
	}
}

func TestStoreCachedFile(t *testing.T) {
	tarball, integrity, _ := cacheFixture(t)
	src := filepath.Join(t.TempDir(), "p.tar.gz")
	if err := os.WriteFile(src, tarball, 0o600); err != nil {
		t.Fatal(err)
	}
	stored, err := pack.StoreCachedFile(integrity, src)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(entrypointBody(t, stored), "one") {
		t.Fatal("wrong content")
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("the caller's file was consumed: %v", err)
	}
	// The wrong digest is refused before anything is extracted.
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	_, err = pack.StoreCachedFile(pack.DigestBytes([]byte("something else")), src)
	if err == nil || !strings.Contains(err.Error(), "integrity mismatch") {
		t.Fatalf("wrong digest: err = %v", err)
	}
	if got := packsRootEntries(t); len(got) != 0 {
		t.Fatalf("a refused tarball left %v in the cache", got)
	}
}

// TestStoreCachedLeavesNothingBehindOnALateFailure: a checksum mismatch only
// shows once the whole archive has streamed past — by which time files have
// been written. None of it may survive: no cache entry, no staging leftovers.
func TestStoreCachedLeavesNothingBehindOnALateFailure(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	all := entriesWithChecksums([]tarEntry{
		{name: "mockly.yaml", body: "protocols: {}\n"},
		{name: "fixtures/early.txt", body: "early"},
		{name: "late.txt", body: "late"},
	})
	// CHECKSUMS.sha256 first; every file but the last one matches it.
	bad := craftTarball(t, []tarEntry{all[2], all[0], all[1], all[3], all[4], {name: "late.txt", body: "LATE"}})
	_, err := pack.StoreCached(pack.DigestBytes(bad), bad)
	if err == nil || !strings.Contains(err.Error(), `checksum mismatch for "late.txt"`) {
		t.Fatalf("err = %v, want the late checksum mismatch", err)
	}
	if got := packsRootEntries(t); len(got) != 0 {
		t.Fatalf("a rejected pack left %v in the cache", got)
	}
	if got, err := pack.LoadCached(pack.DigestBytes(bad)); err != nil || got != nil {
		t.Fatalf("LoadCached after a rejected store = %v, %v", got, err)
	}
}

// damage is a way a cache entry can be wrong. loads says whether LoadCached
// still accepts the entry afterwards (it trusts file contents; Verify and
// StoreCached do not).
type damage struct {
	apply func(t *testing.T, entry string)
	loads bool
	// verify is a fragment of the Verify error, for the damages that load.
	verify string
}

func cacheDamages() map[string]damage {
	content := func(entry string, parts ...string) string {
		return filepath.Join(append([]string{entry, "content"}, parts...)...)
	}
	return map[string]damage{
		"entry from before the tarball was kept": {apply: func(t *testing.T, entry string) {
			if err := os.RemoveAll(entry); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(entry, "mockly.yaml"), "protocols: {}\n")
			writeFile(t, filepath.Join(entry, "manifest.json"), okManifestJSON)
		}},
		"old layout that happens to hold our file names": {apply: func(t *testing.T, entry string) {
			writeFile(t, filepath.Join(entry, "manifest.json"), okManifestJSON)
		}},
		"tarball removed": {apply: func(t *testing.T, entry string) {
			if err := os.Remove(filepath.Join(entry, "pack.tar.gz")); err != nil {
				t.Fatal(err)
			}
		}},
		"content without manifest.json": {apply: func(t *testing.T, entry string) {
			if err := os.Remove(content(entry, "manifest.json")); err != nil {
				t.Fatal(err)
			}
		}},
		"corrupt manifest.json": {apply: func(t *testing.T, entry string) {
			writeFile(t, content(entry, "manifest.json"), "{not json")
		}},
		"manifest.json padded over its size cap": {apply: func(t *testing.T, entry string) {
			// Still valid JSON saying the right things — and 300 KiB of it.
			writeFile(t, content(entry, "manifest.json"), mustRead(t, content(entry, "manifest.json"))+strings.Repeat(" ", pack.MaxManifestBytes))
		}},
		"content is a file": {apply: func(t *testing.T, entry string) {
			if err := os.RemoveAll(content(entry)); err != nil {
				t.Fatal(err)
			}
			writeFile(t, content(entry), "x")
		}},
		"content is a symlink to an extracted copy": {apply: func(t *testing.T, entry string) {
			// Every file in it is right; only it is not the cache's own.
			elsewhere := filepath.Join(t.TempDir(), "content")
			if err := os.Rename(content(entry), elsewhere); err != nil {
				t.Fatal(err)
			}
			symlink(t, elsewhere, content(entry))
		}},
		"manifest.json is a symlink to the same bytes": {apply: func(t *testing.T, entry string) {
			elsewhere := filepath.Join(t.TempDir(), "manifest.json")
			writeFile(t, elsewhere, mustRead(t, content(entry, "manifest.json")))
			if err := os.Remove(content(entry, "manifest.json")); err != nil {
				t.Fatal(err)
			}
			symlink(t, elsewhere, content(entry, "manifest.json"))
		}},
		"tarball is a symlink to the same bytes": {apply: func(t *testing.T, entry string) {
			elsewhere := filepath.Join(t.TempDir(), "pack.tar.gz")
			if err := os.Rename(filepath.Join(entry, "pack.tar.gz"), elsewhere); err != nil {
				t.Fatal(err)
			}
			symlink(t, elsewhere, filepath.Join(entry, "pack.tar.gz"))
		}},
		"tarball is a directory": {apply: func(t *testing.T, entry string) {
			if err := os.Remove(filepath.Join(entry, "pack.tar.gz")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(entry, "pack.tar.gz"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		"entrypoint climbs out of the entry": {apply: func(t *testing.T, entry string) {
			// The confirmed bypass: point the cached manifest at a file
			// dropped in the cache root.
			writeFile(t, filepath.Join(filepath.Dir(filepath.Dir(entry)), "evil.yaml"), "protocols: {}\n")
			writeFile(t, content(entry, "manifest.json"), strings.Replace(okManifestJSON, `"mockly.yaml"`, `"../../../evil.yaml"`, 1))
		}},
		"absolute entrypoint": {apply: func(t *testing.T, entry string) {
			evil := filepath.Join(t.TempDir(), "evil.yaml")
			writeFile(t, evil, "protocols: {}\n")
			writeFile(t, content(entry, "manifest.json"), strings.Replace(okManifestJSON, `"mockly.yaml"`, fmt.Sprintf("%q", filepath.ToSlash(evil)), 1))
		}},
		"entrypoint is a symlink": {apply: func(t *testing.T, entry string) {
			evil := filepath.Join(t.TempDir(), "evil.yaml")
			writeFile(t, evil, "protocols: {}\n")
			if err := os.Remove(content(entry, "mockly.yaml")); err != nil {
				t.Fatal(err)
			}
			symlink(t, evil, content(entry, "mockly.yaml"))
		}},
		"entrypoint missing": {apply: func(t *testing.T, entry string) {
			if err := os.Remove(content(entry, "mockly.yaml")); err != nil {
				t.Fatal(err)
			}
		}},

		// From here on the entry still loads: only a real verification
		// against the tarball notices.
		"source file edited": {loads: true, verify: `"mockly.yaml" does not match the tarball`, apply: func(t *testing.T, entry string) {
			writeFile(t, content(entry, "mockly.yaml"), "protocols: {}\n# tampered\n")
		}},
		"source file and its checksum line edited": {loads: true, verify: `does not match the tarball`, apply: func(t *testing.T, entry string) {
			// The second confirmed bypass: CHECKSUMS.sha256 in the cache
			// agrees with the tampered file.
			tampered := "protocols: {}\n# tampered\n"
			writeFile(t, content(entry, "mockly.yaml"), tampered)
			writeFile(t, content(entry, "CHECKSUMS.sha256"), strings.TrimPrefix(pack.DigestBytes([]byte(tampered)), "sha256-")+"  mockly.yaml\n")
		}},
		"manifest.json edited": {loads: true, verify: `"manifest.json" does not match the tarball`, apply: func(t *testing.T, entry string) {
			data := mustRead(t, content(entry, "manifest.json"))
			writeFile(t, content(entry, "manifest.json"), strings.Replace(data, "8080", "9999", 1))
		}},
		"info.json edited": {loads: true, verify: `"info.json" does not match the tarball`, apply: func(t *testing.T, entry string) {
			writeFile(t, content(entry, "info.json"), mustRead(t, content(entry, "info.json"))+" ")
		}},
		"file added": {loads: true, verify: `unexpected file "extra.yaml"`, apply: func(t *testing.T, entry string) {
			writeFile(t, content(entry, "extra.yaml"), "x")
		}},
		"file added in a new directory": {loads: true, verify: `unexpected directory "sub"`, apply: func(t *testing.T, entry string) {
			writeFile(t, content(entry, "sub", "extra.yaml"), "x")
		}},
		"empty directory added": {loads: true, verify: `unexpected directory "empty"`, apply: func(t *testing.T, entry string) {
			if err := os.Mkdir(content(entry, "empty"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		"metadata file removed": {loads: true, verify: `"info.json" is missing`, apply: func(t *testing.T, entry string) {
			if err := os.Remove(content(entry, "info.json")); err != nil {
				t.Fatal(err)
			}
		}},
		"file replaced by a symlink to the same bytes": {loads: true, verify: `"info.json" is not a regular file`, apply: func(t *testing.T, entry string) {
			elsewhere := filepath.Join(t.TempDir(), "info.json")
			writeFile(t, elsewhere, mustRead(t, content(entry, "info.json")))
			if err := os.Remove(content(entry, "info.json")); err != nil {
				t.Fatal(err)
			}
			symlink(t, elsewhere, content(entry, "info.json"))
		}},
		"symlink added": {loads: true, verify: `"link" is not a regular file`, apply: func(t *testing.T, entry string) {
			symlink(t, "mockly.yaml", content(entry, "link"))
		}},
		"tarball swapped for another valid pack": {loads: true, verify: "integrity mismatch", apply: func(t *testing.T, entry string) {
			other := buildTarball(t, mustRef(t, "reg.example/team/api:1.0.0"), "two")
			if err := os.WriteFile(filepath.Join(entry, "pack.tar.gz"), other, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		"tarball truncated": {loads: true, verify: "truncated", apply: func(t *testing.T, entry string) {
			data := mustRead(t, filepath.Join(entry, "pack.tar.gz"))
			if err := os.WriteFile(filepath.Join(entry, "pack.tar.gz"), []byte(data[:len(data)/2]), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	}
}

// TestCacheEntryDamage walks every way an entry can be wrong through the
// three things that look at it: LoadCached (cheap, always), Verify (the
// --frozen-lockfile check, anchored to the tarball digest) and StoreCached
// with the real bytes in hand, which must replace whatever does not verify.
func TestCacheEntryDamage(t *testing.T) {
	for name, d := range cacheDamages() {
		t.Run(name, func(t *testing.T) {
			tarball, integrity, entry := cacheFixture(t)
			if _, err := pack.StoreCached(integrity, tarball); err != nil {
				t.Fatal(err)
			}
			d.apply(t, entry)

			got, err := pack.LoadCached(integrity)
			if err != nil {
				t.Fatalf("LoadCached: %v", err)
			}
			if (got != nil) != d.loads {
				t.Fatalf("LoadCached returned an entry: %v, want %v", got != nil, d.loads)
			}
			if got != nil {
				err := got.Verify()
				if err == nil || !strings.Contains(err.Error(), d.verify) {
					t.Fatalf("Verify = %v, want an error containing %q", err, d.verify)
				}
			}

			stored, err := pack.StoreCached(integrity, tarball)
			if err != nil {
				t.Fatalf("StoreCached over the damaged entry: %v", err)
			}
			if !strings.Contains(entrypointBody(t, stored), `"one"`) || strings.Contains(entrypointBody(t, stored), "tampered") {
				t.Fatalf("the damaged entry was returned instead of being replaced: %q", entrypointBody(t, stored))
			}
			if err := stored.Verify(); err != nil {
				t.Fatalf("Verify after repair: %v", err)
			}
			if again, err := pack.LoadCached(integrity); err != nil || again == nil {
				t.Fatalf("after repair: LoadCached = %v, %v", again, err)
			}
			if got := packsRootEntries(t); len(got) != 1 {
				t.Fatalf("cache holds %v after the repair, want just the pack", got)
			}
		})
	}
}

// TestVerifyUsesTheTarballsManifest: after Verify the manifest in use is the
// one read from the verified tarball, whatever was loaded before.
func TestVerifyUsesTheTarballsManifest(t *testing.T) {
	tarball, integrity, _ := cacheFixture(t)
	stored, err := pack.StoreCached(integrity, tarball)
	if err != nil {
		t.Fatal(err)
	}
	stored.Manifest = &pack.Manifest{Name: "other/pack", Entrypoint: "mockly.yaml"}
	if err := stored.Verify(); err != nil {
		t.Fatal(err)
	}
	if stored.Manifest.Name != "team/api" {
		t.Fatalf("Manifest.Name = %q after Verify", stored.Manifest.Name)
	}
	// A CachedPack that didn't come from the cache can't be verified.
	if err := (&pack.CachedPack{Dir: stored.Dir, Manifest: stored.Manifest}).Verify(); err == nil {
		t.Fatal("Verify of a hand-built CachedPack succeeded")
	}
}

func TestStoreCachedRemovesStaleTempDirs(t *testing.T) {
	tarball, integrity, dir := cacheFixture(t)
	root := filepath.Dir(dir)
	stale := filepath.Join(root, "."+strings.Repeat("d", 64)+".tmp-123")
	staleOld := filepath.Join(root, "."+strings.Repeat("e", 64)+".tmp-123.old") // a replaced entry, moved aside
	fresh := filepath.Join(root, "."+strings.Repeat("c", 64)+".tmp-456")
	foreign := filepath.Join(root, ".deadbeef.tmp-123")                      // not named after a digest: not this cache's
	foreign64 := filepath.Join(root, "."+strings.Repeat("z", 64)+".tmp-123") // nor is this: 64 characters, but no digest
	other := filepath.Join(root, "not-a-temp")
	// Old dot-entries that are not this package's temp files must survive.
	dotDir := filepath.Join(root, ".unrelated")
	dotFile := filepath.Join(root, ".DS_Store")
	almost := filepath.Join(root, ".tmp") // no "-<random>" marker
	for _, d := range []string{stale, staleOld, fresh, foreign, foreign64, other, dotDir, almost} {
		writeFile(t, filepath.Join(d, "f"), "x")
	}
	writeFile(t, dotFile, "x")
	old := time.Now().Add(-48 * time.Hour)
	for _, d := range []string{stale, staleOld, foreign, foreign64, other, dotDir, dotFile, almost} {
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := pack.StoreCached(integrity, tarball); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{stale, staleOld} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("stale temp dir %s still there (stat err = %v)", filepath.Base(d), err)
		}
	}
	for _, d := range []string{fresh, foreign, foreign64, other, dotDir, dotFile, almost} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s should have been left alone: %v", filepath.Base(d), err)
		}
	}
}

// invalidate leaves an entry at the digest's path that LoadCached does not
// accept (a half-extracted directory), as an older version or a damaged disk
// would.
func invalidate(t *testing.T, entry string) {
	t.Helper()
	if err := os.RemoveAll(entry); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(entry, "content", "mockly.yaml"), "half extracted")
	writeFile(t, filepath.Join(entry, "content", "sub", "more.txt"), "x")
}

// checkUsable fails if p is not a complete, verifying cache entry.
func checkUsable(p *pack.CachedPack) error {
	data, err := os.ReadFile(p.EntrypointPath())
	if err != nil {
		return fmt.Errorf("returned a pack whose entrypoint is gone: %w", err)
	}
	if !strings.Contains(string(data), `"one"`) {
		return fmt.Errorf("returned the wrong content: %q", data)
	}
	return p.Verify()
}

// TestStoreCachedConcurrentOverInvalidEntry is the regression test for
// concurrent stores of one digest over a pre-existing invalid entry deleting
// each other's result: callers got a CachedPack whose files were gone,
// "directory not empty" or "file exists" (82 failures in 200 rounds of 8).
// Run with -race.
func TestStoreCachedConcurrentOverInvalidEntry(t *testing.T) {
	tarball, integrity, entry := cacheFixture(t)
	rounds := 25
	if testing.Short() {
		rounds = 5
	}
	const workers = 8
	for round := 0; round < rounds; round++ {
		invalidate(t, entry)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				p, err := pack.StoreCached(integrity, tarball)
				if err == nil {
					err = checkUsable(p)
				}
				errs[i] = err
			}(i)
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d, goroutine %d: %v", round, i, err)
			}
		}
		if got := packsRootEntries(t); len(got) != 1 {
			t.Fatalf("round %d: cache holds %v, want just the pack", round, got)
		}
	}
}

const (
	storeHelperCacheEnv   = "MOCKLY_TEST_STORE_HELPER_CACHE"
	storeHelperTarballEnv = "MOCKLY_TEST_STORE_HELPER_TARBALL"
)

// TestStoreCachedConcurrentAcrossProcesses does the same from separate
// processes sharing one cache directory, as parallel CI jobs do: the test
// binary re-executes itself as the workers.
func TestStoreCachedConcurrentAcrossProcesses(t *testing.T) {
	if path := os.Getenv(storeHelperTarballEnv); path != "" {
		storeHelper(t, path)
		return
	}
	tarball, integrity, entry := cacheFixture(t)
	tarballPath := filepath.Join(t.TempDir(), "p.tar.gz")
	if err := os.WriteFile(tarballPath, tarball, 0o644); err != nil {
		t.Fatal(err)
	}
	rounds, workers := 5, 6
	if testing.Short() {
		rounds = 2
	}
	for round := 0; round < rounds; round++ {
		invalidate(t, entry)
		outs := make([]bytes.Buffer, workers)
		cmds := make([]*exec.Cmd, workers)
		for i := range cmds {
			cmd := exec.Command(os.Args[0], "-test.run=^TestStoreCachedConcurrentAcrossProcesses$", "-test.v")
			cmd.Env = append(os.Environ(),
				storeHelperTarballEnv+"="+tarballPath,
				storeHelperCacheEnv+"="+os.Getenv("MOCKLY_CACHE_DIR"))
			cmd.Stdout, cmd.Stderr = &outs[i], &outs[i]
			cmds[i] = cmd
		}
		for _, cmd := range cmds {
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
		}
		for i, cmd := range cmds {
			if err := cmd.Wait(); err != nil {
				t.Errorf("round %d, process %d: %v\n%s", round, i, err, outs[i].String())
			}
		}
		if t.Failed() {
			return
		}
		got, err := pack.LoadCached(integrity)
		if err != nil || got == nil {
			t.Fatalf("round %d: LoadCached = %v, %v", round, got, err)
		}
		if err := checkUsable(got); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if entries := packsRootEntries(t); len(entries) != 1 {
			t.Fatalf("round %d: cache holds %v, want just the pack", round, entries)
		}
	}
}

// storeHelper is one worker process: it stores the tarball several times
// (another worker may invalidate nothing, but they all race for the entry)
// and checks what it got back each time.
func storeHelper(t *testing.T, tarballPath string) {
	t.Setenv("MOCKLY_CACHE_DIR", os.Getenv(storeHelperCacheEnv))
	tarball, err := os.ReadFile(tarballPath)
	if err != nil {
		t.Fatal(err)
	}
	integrity := pack.DigestBytes(tarball)
	for i := 0; i < 3; i++ {
		var p *pack.CachedPack
		if i%2 == 0 {
			p, err = pack.StoreCachedFile(integrity, tarballPath)
		} else {
			p, err = pack.StoreCached(integrity, tarball)
		}
		if err != nil {
			t.Fatalf("store %d: %v", i, err)
		}
		if err := checkUsable(p); err != nil {
			t.Fatalf("store %d: %v", i, err)
		}
	}
}

// TestLoadCachedRequiresRealDirectoriesOnTheWayToTheEntrypoint: an
// entrypoint in a subdirectory must be reached through real directories; a
// link in the way would have the cache serve a file from anywhere.
func TestLoadCachedRequiresRealDirectoriesOnTheWayToTheEntrypoint(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "pack.yaml"), "entrypoint: conf/deep/mockly.yaml\n")
	writeFile(t, filepath.Join(src, "conf", "deep", "mockly.yaml"), "protocols:\n  http:\n    enabled: true\n    port: 8080\n")
	res, err := pack.Build(src, mustRef(t, "reg.example/team/api:1.0.0"), pack.BuildOptions{OutputPath: filepath.Join(t.TempDir(), "p.tar.gz")})
	if err != nil {
		t.Fatal(err)
	}
	integrity := "sha256-" + res.Tarball.SHA256
	stored, err := pack.StoreCachedFile(integrity, res.TarballPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := pack.LoadCached(integrity); err != nil || got == nil || got.EntrypointPath() != filepath.Join(stored.Dir, "conf", "deep", "mockly.yaml") {
		t.Fatalf("LoadCached = %+v, %v", got, err)
	}
	for _, linked := range []string{"conf/deep", "conf"} {
		t.Run(linked, func(t *testing.T) {
			dir := filepath.Join(stored.Dir, filepath.FromSlash(linked))
			elsewhere := filepath.Join(t.TempDir(), "moved")
			if err := os.Rename(dir, elsewhere); err != nil {
				t.Fatal(err)
			}
			symlink(t, elsewhere, dir)
			if _, err := os.Stat(filepath.Join(stored.Dir, "conf", "deep", "mockly.yaml")); err != nil {
				t.Fatalf("fixture: the entrypoint is not reachable through the link: %v", err)
			}
			if got, err := pack.LoadCached(integrity); err != nil || got != nil {
				t.Fatalf("LoadCached = %+v, %v; want the entry not to count as cached", got, err)
			}
			// Put it back for the next case.
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(elsewhere, dir); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestCacheRefusesMalformedIntegrity: the digest becomes a directory name,
// so nothing but "sha256-" and 64 lower-case hex digits gets that far.
func TestCacheRefusesMalformedIntegrity(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	good := strings.Repeat("a", 64)
	if got, err := pack.LoadCached("sha256-" + good); err != nil || got != nil {
		t.Fatalf("a well-formed digest that is not cached: %v, %v", got, err)
	}
	for name, integrity := range map[string]string{
		"empty":             "",
		"no prefix":         good,
		"other algorithm":   "sha512-" + good,
		"upper-case prefix": "SHA256-" + good,
		"63 digits":         "sha256-" + good[:63],
		"65 digits":         "sha256-" + good + "a",
		"upper-case hex":    "sha256-" + strings.Repeat("A", 64),
		"not hex":           "sha256-" + strings.Repeat("g", 64),
		"path traversal":    "sha256-" + strings.Repeat("a", 58) + "/../..",
		"dots":              "sha256-" + strings.Repeat(".", 64),
		"backslashes":       "sha256-" + strings.Repeat(`\`, 64),
		"trailing newline":  "sha256-" + good[:63] + "\n",
		"empty digest":      "sha256-",
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := pack.LoadCached(integrity); err == nil || !strings.Contains(err.Error(), "malformed integrity") {
				t.Errorf("LoadCached = %v, %v", got, err)
			}
			if got, err := pack.StoreCached(integrity, []byte("x")); err == nil || !strings.Contains(err.Error(), "malformed integrity") {
				t.Errorf("StoreCached = %v, %v", got, err)
			}
			if got := packsRootEntries(t); len(got) != 0 {
				t.Fatalf("the cache holds %v", got)
			}
		})
	}
}

// TestStoreCachedLeavesTheStagingOfLiveStoresAlone is the regression test
// for the clean-up of abandoned staging directories going by age alone: the
// packs directory is shared by the stores of every digest, each under its
// own lock, so a download that took over an hour had its staging directory
// deleted from under it by an unrelated install. A staging directory is now
// only removed when nobody holds its digest's lock.
func TestStoreCachedLeavesTheStagingOfLiveStoresAlone(t *testing.T) {
	tarball, integrity, dir := cacheFixture(t)
	root := filepath.Dir(dir)
	slow, crashed := strings.Repeat("5", 64), strings.Repeat("c", 64)
	slowStage := filepath.Join(root, "."+slow+".tmp-111")
	crashedStage := filepath.Join(root, "."+crashed+".tmp-222")
	old := time.Now().Add(-3 * time.Hour)
	for _, d := range []string{slowStage, crashedStage} {
		writeFile(t, filepath.Join(d, "pack.tar.gz"), "partial download")
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
	}
	// Somebody is still at work on the slow one: they hold its lock.
	lockPath, err := pack.PackLockPath(slow)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	held, err := pack.TryLockFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pack.StoreCached(integrity, tarball); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, filepath.Join(slowStage, "pack.tar.gz")); got != "partial download" {
		t.Fatal("the staging directory of a store in progress was touched")
	}
	if _, err := os.Stat(crashedStage); !os.IsNotExist(err) {
		t.Errorf("the staging directory nobody holds the lock of is still there (stat: %v)", err)
	}

	// Once its owner is gone it is a leftover like any other. (Another
	// digest has to be stored for the clean-up to run again.)
	if err := held.Unlock(); err != nil {
		t.Fatal(err)
	}
	other := buildTarball(t, mustRef(t, "reg.example/team/api:1.0.0"), "two")
	if _, err := pack.StoreCached(pack.DigestBytes(other), other); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(slowStage); !os.IsNotExist(err) {
		t.Errorf("the abandoned staging directory is still there (stat: %v)", err)
	}
	// The lock that was taken to check has been given back.
	if again, err := pack.TryLockFile(lockPath); err != nil {
		t.Errorf("the clean-up kept the digest's lock: %v", err)
	} else {
		again.Unlock() //nolint:errcheck,gosec
	}
}

// TestStoreCachedRechecksTheDigestOfWhatItExtracted: the tarball is hashed
// as it arrives and again as it is extracted; if the file changed between
// the two, what was extracted is not what was verified, and nothing is
// cached.
func TestStoreCachedRechecksTheDigestOfWhatItExtracted(t *testing.T) {
	tarball, integrity, _ := cacheFixture(t)
	other := buildTarball(t, mustRef(t, "reg.example/team/api:1.0.0"), "other bytes on disk")
	_, err := pack.StoreCachedWith(integrity, func(dst string) (string, error) {
		// What arrived hashed right; what is on disk is something else.
		return strings.TrimPrefix(pack.DigestBytes(tarball), "sha256-"), os.WriteFile(dst, other, 0o644)
	})
	var mismatch *pack.IntegrityError
	if !errors.As(err, &mismatch) || mismatch.Want != integrity || mismatch.Got != pack.DigestBytes(other) {
		t.Fatalf("err = %v, want an integrity mismatch", err)
	}
	if got := packsRootEntries(t); len(got) != 0 {
		t.Fatalf("the cache holds %v", got)
	}
	// And a digest that is wrong on arrival never gets as far as being parsed.
	_, err = pack.StoreCachedWith(integrity, func(dst string) (string, error) {
		return strings.TrimPrefix(pack.DigestBytes(other), "sha256-"), os.WriteFile(dst, []byte("not even gzip"), 0o644)
	})
	if !errors.As(err, &mismatch) || mismatch.Got != pack.DigestBytes(other) {
		t.Fatalf("err = %v, want an integrity mismatch (not a parse error)", err)
	}
}
