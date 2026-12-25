package pack_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// under reports whether path is inside dir.
func under(path string, dir func() (string, error)) bool {
	root, err := dir()
	if err != nil {
		return false
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		real = root
	}
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		p = path
	}
	return strings.HasPrefix(p, real+string(filepath.Separator))
}

// frozenFixture is a registry with team/api:1.0.0, a lock pinning it and a
// warm cache.
func frozenFixture(t *testing.T) (reg *testRegistry, sp []pack.Spec, lock *pack.LockFile, cacheEntry string) {
	t.Helper()
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg = newTestRegistry(t)
	reg.publish("team/api:1.0.0", "genuine", 8080)
	sp = specs(reg.ref("team/api:^1.0.0"))
	_, lock, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cacheEntry, err = pack.PackCacheDir(strings.TrimPrefix(lock.Find(reg.host+"/team/api").Integrity, "sha256-"))
	if err != nil {
		t.Fatal(err)
	}
	return reg, sp, lock, cacheEntry
}

// TestFrozenInstallHandsOutPrivateSnapshots is the regression test for the
// gap between --frozen-lockfile verifying the cache and the config loader
// reading it: what was verified was the shared cache directory, and what
// was read later was whatever that directory held by then. A frozen install
// now returns a private copy made from the pinned tarball.
func TestFrozenInstallHandsOutPrivateSnapshots(t *testing.T) {
	_, sp, lock, cacheEntry := frozenFixture(t)
	in := installer(t)
	got, _, err := in.Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeFrozen})
	if err != nil {
		t.Fatal(err)
	}
	p := got[0].Pack
	if under(p.Dir, pack.PacksRoot) || !under(p.Dir, pack.SnapshotsRoot) {
		t.Fatalf("a frozen install returned %s: want a private copy under the snapshots directory, not the shared cache", p.Dir)
	}
	if !strings.Contains(entrypointBody(t, p), "genuine") || p.Integrity() != lock.Packs[0].Integrity {
		t.Fatalf("snapshot content %q, integrity %s", entrypointBody(t, p), p.Integrity())
	}
	for _, name := range []string{"manifest.json", "info.json", "CHECKSUMS.sha256", "mockly.yaml"} {
		if mustRead(t, filepath.Join(p.Dir, name)) != mustRead(t, filepath.Join(cacheEntry, "content", name)) {
			t.Errorf("%s in the snapshot differs from the cache entry", name)
		}
	}
	if p.TarballPath() != filepath.Join(cacheEntry, "pack.tar.gz") {
		t.Errorf("TarballPath = %s", p.TarballPath())
	}
	if err := p.Verify(); err != nil {
		t.Errorf("the snapshot does not verify against the pinned tarball: %v", err)
	}
	if runtime.GOOS != "windows" {
		for dir := filepath.Dir(p.Dir); under(dir, pack.SnapshotsRoot); dir = filepath.Dir(dir) {
			if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm()&0o077 != 0 {
				t.Errorf("%s has mode %v: others can get into the snapshot", dir, fi.Mode().Perm())
			}
		}
	}

	// What happens to the cache from here on does not reach the snapshot.
	writeFile(t, filepath.Join(cacheEntry, "content", "mockly.yaml"), "protocols: {}\n# tampered after the check\n")
	if body := entrypointBody(t, p); !strings.Contains(body, "genuine") || strings.Contains(body, "tampered") {
		t.Fatalf("the pack in use changed with the cache: %q", body)
	}

	// A second install by the same Installer leaves the first one's copy.
	if err := os.RemoveAll(filepath.Join(cacheEntry, "content")); err != nil {
		t.Fatal(err)
	}
	if _, err := pack.StoreCachedFile(lock.Packs[0].Integrity, filepath.Join(cacheEntry, "pack.tar.gz")); err != nil {
		t.Fatal(err)
	}
	again, _, err := in.Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeFrozen})
	if err != nil {
		t.Fatal(err)
	}
	if again[0].Pack.Dir == p.Dir {
		t.Fatal("two installs share one snapshot")
	}
	if !strings.Contains(entrypointBody(t, p), "genuine") || !strings.Contains(entrypointBody(t, again[0].Pack), "genuine") {
		t.Fatal("a snapshot is unreadable while its Installer is open")
	}

	// Close removes them all, and only them.
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{p.Dir, again[0].Pack.Dir} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("after Close %s is still there (stat: %v)", dir, err)
		}
	}
	root, _ := pack.SnapshotsRoot()
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Errorf("after Close the snapshots directory holds %v", entries)
	}
	if cached, err := pack.LoadCached(lock.Packs[0].Integrity); err != nil || cached == nil {
		t.Fatalf("Close touched the cache: %v, %v", cached, err)
	}
	if err := in.Close(); err != nil {
		t.Fatalf("a second Close: %v", err)
	}
	// And the Installer still works.
	third, _, err := in.Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeFrozen})
	if err != nil || !strings.Contains(entrypointBody(t, third[0].Pack), "genuine") {
		t.Fatalf("install after Close: %v", err)
	}
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestOnlyFrozenInstallsMakeSnapshots: the other modes hand out the shared
// cache entry, as before, and Close has nothing to remove.
func TestOnlyFrozenInstallsMakeSnapshots(t *testing.T) {
	_, sp, lock, cacheEntry := frozenFixture(t)
	for name, mode := range map[string]pack.Mode{"locked": pack.ModeLocked, "update": pack.ModeUpdate} {
		in := installer(t)
		got, _, err := in.Install(context.Background(), sp, lock, pack.InstallOptions{Mode: mode})
		if err != nil {
			t.Fatal(err)
		}
		if got[0].Pack.Dir != filepath.Join(cacheEntry, "content") {
			t.Errorf("%s: Pack.Dir = %s, want the cache entry", name, got[0].Pack.Dir)
		}
		if err := in.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(got[0].Pack.Dir); err != nil {
			t.Fatalf("%s: Close removed the cache entry: %v", name, err)
		}
	}
	root, _ := pack.SnapshotsRoot()
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Errorf("a snapshots directory was created without a frozen install (stat: %v)", err)
	}
}

// TestFrozenSnapshotOfAFreshDownload: a pack that had to be downloaded is
// handed out as a snapshot too.
func TestFrozenSnapshotOfAFreshDownload(t *testing.T) {
	_, sp, lock, _ := frozenFixture(t)
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir()) // a cold cache
	in := installer(t)
	defer in.Close() //nolint:errcheck
	got, _, err := in.Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeFrozen})
	if err != nil {
		t.Fatal(err)
	}
	if !under(got[0].Pack.Dir, pack.SnapshotsRoot) || !strings.Contains(entrypointBody(t, got[0].Pack), "genuine") {
		t.Fatalf("Pack.Dir = %s", got[0].Pack.Dir)
	}
	if cacheEntries(t) != 1 {
		t.Fatalf("%d cache entries", cacheEntries(t))
	}
}

// TestFrozenSnapshotIsMadeFromThePinnedBytes: the copy is extracted from the
// cached tarball in the pass that hashes it, so a tarball swapped in right
// after the cache was verified is caught — it is not what the lock pins.
func TestFrozenSnapshotIsMadeFromThePinnedBytes(t *testing.T) {
	reg, sp, lock, _ := frozenFixture(t)
	other := buildTarball(t, reg.ref("team/api:1.0.0"), "swapped in")
	swapped := false
	defer pack.SetSnapshotHook(func(tarballPath string) {
		swapped = true
		if err := os.WriteFile(tarballPath, other, 0o644); err != nil {
			t.Error(err)
		}
	})()
	in := installer(t)
	defer in.Close() //nolint:errcheck
	_, _, err := in.Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeFrozen})
	if !swapped {
		t.Fatal("the hook was never called: the test proves nothing")
	}
	var mismatch *pack.IntegrityError
	if !errors.As(err, &mismatch) || mismatch.Want != lock.Packs[0].Integrity || mismatch.Got != pack.DigestBytes(other) {
		t.Fatalf("err = %v, want an integrity mismatch against the lock", err)
	}
	if !strings.Contains(err.Error(), "mockly cache clean") || !strings.Contains(err.Error(), reg.host+"/team/api:1.0.0") {
		t.Errorf("err = %v, want it to name the pack and the way out", err)
	}
}

// TestSnapshotsOfDeadProcessesAreRemoved: a process that died without
// closing its Installer leaves a directory nobody holds the lock of; the
// next frozen install clears it away, and leaves alone one that is in use.
func TestSnapshotsOfDeadProcessesAreRemoved(t *testing.T) {
	_, sp, lock, _ := frozenFixture(t)
	root, err := pack.SnapshotsRoot()
	if err != nil {
		t.Fatal(err)
	}
	dead, live := filepath.Join(root, "00000000deadbeef"), filepath.Join(root, "00000000cafef00d")
	for _, dir := range []string{dead, live} {
		writeFile(t, filepath.Join(dir, "1-x", "content", "mockly.yaml"), "left behind")
		writeFile(t, dir+".lock", "")
	}
	held, err := pack.TryLockFile(live + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Unlock() //nolint:errcheck

	in := installer(t)
	defer in.Close() //nolint:errcheck
	if _, _, err := in.Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeFrozen}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Errorf("the dead process's snapshot is still there (stat: %v)", err)
	}
	if _, err := os.Stat(dead + ".lock"); !os.IsNotExist(err) {
		t.Errorf("the dead process's lock file is still there (stat: %v)", err)
	}
	if got := mustRead(t, filepath.Join(live, "1-x", "content", "mockly.yaml")); got != "left behind" {
		t.Errorf("a snapshot whose lock is held was touched")
	}
	// Two Installers at once do not clear each other's.
	other := installer(t)
	defer other.Close() //nolint:errcheck
	theirs, _, err := other.Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeFrozen})
	if err != nil {
		t.Fatal(err)
	}
	third := installer(t)
	defer third.Close() //nolint:errcheck
	if _, _, err := third.Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeFrozen}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(entrypointBody(t, theirs[0].Pack), "genuine") {
		t.Fatal("one Installer's snapshot was removed by another's install")
	}
}

// TestMinVersionIsCheckedOnTheLockedWarmCachePath: with a lock and a warm
// cache nothing is fetched, and the pack's minimum version is still checked
// — first, before the conflict check gets to complain about a pack this
// mockly could not run anyway.
func TestMinVersionIsCheckedOnTheLockedWarmCachePath(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publishPack("team/api:1.0.0", "v1", 8080, "description: needs a new mockly\nmockly_min_version: 2.5.0\n")
	sp := specs(reg.ref("team/api:1.0.0"))
	_, lock, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{}) // a development build: not enforced
	if err != nil {
		t.Fatal(err)
	}
	reg.reset()
	withMocklyVersion(t, "v2.4.9")
	conflicting := pack.Footprint{"grpc": {{Port: 8080}}}
	want := reg.host + "/team/api:1.0.0 requires mockly 2.5.0 or newer, but this is mockly 2.4.9"
	for name, opts := range map[string]pack.InstallOptions{
		"locked":                    {},
		"frozen":                    {Mode: pack.ModeFrozen},
		"locked, with a conflict":   {Local: conflicting},
		"frozen, with a conflict":   {Mode: pack.ModeFrozen, Local: conflicting},
		"locked, no conflict check": {SkipConflictCheck: true},
	} {
		in := installer(t)
		_, _, err := in.Install(context.Background(), sp, lock, opts)
		in.Close() //nolint:errcheck,gosec
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", name, err, want)
		}
	}
	if n := len(reg.requests); n != 0 {
		t.Errorf("%d requests were made with a lock and a warm cache", n)
	}
	withMocklyVersion(t, "v2.5.0")
	in := installer(t)
	defer in.Close() //nolint:errcheck
	if _, _, err := in.Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeFrozen}); err != nil {
		t.Fatalf("new enough: %v", err)
	}
}

// TestSnapshotLockFilesAreRemovedWhereOpenFilesCantBe is the regression test
// for snapshot lock files deleted while still open: on Windows (where a file
// another handle has open can't be deleted) neither an Installer's Close nor
// the clean-up of a dead process's snapshots ever removed a .lock, and they
// piled up. The stub gives every OS that rule.
func TestSnapshotLockFilesAreRemovedWhereOpenFilesCantBe(t *testing.T) {
	_, sp, lock, _ := frozenFixture(t)
	defer pack.StubSnapshotLockRemoval()()
	root, err := pack.SnapshotsRoot()
	if err != nil {
		t.Fatal(err)
	}
	// A crashed process's snapshot: a directory and a lock nobody holds.
	writeFile(t, filepath.Join(root, "0123456789abcdef", "1-x", "content", "f"), "left behind")
	writeFile(t, filepath.Join(root, "0123456789abcdef.lock"), "")

	in := installer(t)
	if _, _, err := in.Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeFrozen}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"0123456789abcdef", "0123456789abcdef.lock"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Errorf("the dead snapshot's %s is still there (stat: %v)", name, err)
		}
	}
	if err := in.Close(); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("after Close the snapshots directory holds %v", names)
	}
}
