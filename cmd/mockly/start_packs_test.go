package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

// start loads the fixture's effective config the way `mockly start` does.
func (f *packFixture) start(opts pack.InstallOptions) (*config.Config, error) {
	f.t.Helper()
	return loadEffectiveConfig(context.Background(), f.cfgPath, opts)
}

func (f *packFixture) mustStart(opts pack.InstallOptions) *config.Config {
	f.t.Helper()
	cfg, err := f.start(opts)
	if err != nil {
		f.t.Fatalf("start: %v", err)
	}
	return cfg
}

// wipeCache empties the pack cache, as on a fresh CI runner.
func wipeCache(t *testing.T) {
	t.Helper()
	root, err := pack.PacksRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
}

// TestWarmStartLeavesLockUntouched is the regression test for plain
// `mockly start` rewriting mockly.lock on every run: with everything pinned
// and cached, the file must not be touched and the registry not contacted.
func TestWarmStartLeavesLockUntouched(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:^1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustStart(pack.InstallOptions{})

	// A hand-added comment and an old mtime: both must survive.
	lock := "# reviewed 2026-01-01\n" + readFile(t, f.lockPath)
	writeTestFile(t, f.lockPath, lock)
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(f.lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	f.requests.Store(0)

	f.mustStart(pack.InstallOptions{})
	if got := readFile(t, f.lockPath); got != lock {
		t.Fatalf("a warm start rewrote mockly.lock:\n%s", got)
	}
	if fi, err := os.Stat(f.lockPath); err != nil || !fi.ModTime().Equal(old) {
		t.Fatalf("a warm start touched mockly.lock (mtime %v, err %v)", fi.ModTime(), err)
	}
	if n := f.requests.Load(); n != 0 {
		t.Fatalf("a warm start made %d registry request(s), want none", n)
	}
}

// TestStartFromReadOnlyConfigDir: a read-only config directory (a ":ro"
// Docker mount) must not stop a start whose lock is current — but a lock
// that needs updating and can't be written is still an error.
func TestStartFromReadOnlyConfigDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:^1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustStart(pack.InstallOptions{})

	dir := filepath.Dir(f.cfgPath)
	readOnly := func(ro bool) {
		t.Helper()
		mode := fs.FileMode(0o755)
		if ro {
			mode = 0o555
		}
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { readOnly(false) })

	readOnly(true)
	f.mustStart(pack.InstallOptions{})

	// Editing the tag makes the lock stale: it has to be rewritten.
	readOnly(false)
	writeTestFile(t, f.cfgPath, "packs:\n  - ref: "+f.host+"/team/api:1.0.0\n")
	readOnly(true)
	if _, err := f.start(pack.InstallOptions{}); err == nil || !strings.Contains(err.Error(), pack.LockFileName) {
		t.Fatalf("err = %v, want a failure to write %s", err, pack.LockFileName)
	}
}

// TestNoPacksNeverReadsLock is the regression test for a project without
// packs: failing to start (and to reload) over a mockly.lock it has no use
// for.
func TestNoPacksNeverReadsLock(t *testing.T) {
	for name, lock := range map[string]string{
		"unparseable":   "packs: [not yaml\n",
		"other version": "version: 99\npacks: []\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t, "protocols:\n  http:\n    enabled: true\n    port: 8080\n")
			writeTestFile(t, f.lockPath, lock)
			cfg := f.mustStart(pack.InstallOptions{})
			if cfg.Protocols.HTTP == nil || cfg.Protocols.HTTP.Port != 8080 {
				t.Fatalf("config = %+v", cfg.Protocols.HTTP)
			}
			f.mustStart(pack.InstallOptions{Mode: pack.ModeFrozen})
			if _, err := reloadConfig(f.cfgPath); err != nil {
				t.Fatalf("reload: %v", err)
			}
			if got := readFile(t, f.lockPath); got != lock {
				t.Fatalf("mockly.lock was rewritten:\n%s", got)
			}
		})
	}
}

func TestStartFrozenLockfileRejectsStaleTag(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:^1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.publish("team/api:2.0.0", "/x")
	f.mustRun(fetchCmd)
	lock := readFile(t, f.lockPath)

	writeTestFile(t, f.cfgPath, "packs:\n  - ref: "+f.host+"/team/api:^2.0.0\n")
	err := f.run(startCmd, "--frozen-lockfile")
	if err == nil || !strings.Contains(err.Error(), pack.LockFileName) || !strings.Contains(err.Error(), "team/api") {
		t.Fatalf("err = %v, want a stale-lock error naming team/api", err)
	}
	if got := readFile(t, f.lockPath); got != lock {
		t.Fatalf("--frozen-lockfile rewrote mockly.lock:\n%s", got)
	}
}

// TestFrozenColdCacheFetchesAndVerifies: --frozen-lockfile on a machine with
// an empty cache (CI) downloads what the lock pins — and only that.
func TestFrozenColdCacheFetchesAndVerifies(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:^1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustRun(fetchCmd)
	lock := readFile(t, f.lockPath)
	f.publish("team/api:1.1.0", "/x")

	wipeCache(t)
	f.requests.Store(0)
	cfg := f.mustStart(pack.InstallOptions{Mode: pack.ModeFrozen})
	if got := cfg.Protocols.HTTP.Mocks[0].Response.Body.Literal; got != "team/api:1.0.0" {
		t.Fatalf("served %q, want the pinned 1.0.0", got)
	}
	if f.requests.Load() == 0 || cachedPacks(t) != 1 {
		t.Fatalf("requests = %d, cached packs = %d: the pinned pack was not fetched", f.requests.Load(), cachedPacks(t))
	}
	if got := readFile(t, f.lockPath); got != lock {
		t.Fatalf("--frozen-lockfile rewrote mockly.lock:\n%s", got)
	}

	// The registry now serves other bytes for the pinned version.
	wipeCache(t)
	tarball := filepath.Join(f.layout.Root, "v1", "packs", "team", "api", "1.0.0", "pack.tar.gz")
	other := filepath.Join(f.layout.Root, "v1", "packs", "team", "api", "1.1.0", "pack.tar.gz")
	writeTestFile(t, tarball, readFile(t, other))
	if _, err := f.start(pack.InstallOptions{Mode: pack.ModeFrozen}); err == nil || !strings.Contains(err.Error(), "integrity") {
		t.Fatalf("err = %v, want an integrity mismatch", err)
	}
	if n := cachedPacks(t); n != 0 {
		t.Fatalf("%d pack(s) cached after a failed verification", n)
	}
}

// TestPortOverridesApplyBeforeConflictCheck is the regression test for
// --api-port/--ui-port being applied after the conflict pre-check, which then
// judged packs against ports Mockly wasn't going to bind.
func TestPortOverridesApplyBeforeConflictCheck(t *testing.T) {
	httpOn := func(port string) string {
		return "protocols:\n  http:\n    enabled: true\n    port: " + port + "\n    mocks:\n      - id: m\n        request: {method: GET, path: /x}\n        response: {status: 200}\n"
	}
	t.Cleanup(func() { apiPort, uiPort = 0, 0 })

	// The pack binds the default management API port, which is moved away.
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publishConfig("team/api:1.0.0", httpOn("9091"))
	apiPort, uiPort = 0, 0
	if _, err := f.start(pack.InstallOptions{}); err == nil || !strings.Contains(err.Error(), "9091") {
		t.Fatalf("err = %v, want a conflict on the default API port 9091", err)
	}
	apiPort = 9999
	cfg := f.mustStart(pack.InstallOptions{})
	if cfg.Mockly.API.Port != 9999 {
		t.Fatalf("api port = %d, want the override", cfg.Mockly.API.Port)
	}

	// The pack binds the port the management API/UI is moved to.
	f = newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publishConfig("team/api:1.0.0", httpOn("9999"))
	apiPort, uiPort = 0, 0
	f.mustStart(pack.InstallOptions{})
	apiPort = 9999
	if _, err := f.start(pack.InstallOptions{}); err == nil || !strings.Contains(err.Error(), "9999") {
		t.Fatalf("err = %v, want a conflict with --api-port 9999", err)
	}
	apiPort, uiPort = 0, 9999
	if _, err := f.start(pack.InstallOptions{}); err == nil || !strings.Contains(err.Error(), "9999") {
		t.Fatalf("err = %v, want a conflict with --ui-port 9999", err)
	}
}

// TestWatchReloadReportsNewPackNeedsRestart: a running instance never
// fetches, so a pack added to packs: under --watch must say what to do.
func TestWatchReloadReportsNewPackNeedsRestart(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.publish("team/more:1.0.0", "/y")
	f.mustStart(pack.InstallOptions{})
	lock := readFile(t, f.lockPath)
	if _, err := reloadConfig(f.cfgPath); err != nil {
		t.Fatalf("reload: %v", err)
	}

	writeTestFile(t, f.cfgPath, readFile(t, f.cfgPath)+"  - ref: "+f.host+"/team/more:1.0.0\n")
	f.requests.Store(0)
	_, err := reloadConfig(f.cfgPath)
	if err == nil || !strings.Contains(err.Error(), "team/more") || !strings.Contains(err.Error(), "restart") {
		t.Fatalf("err = %v, want team/more reported as needing a restart", err)
	}
	if n := f.requests.Load(); n != 0 {
		t.Fatalf("a reload made %d registry request(s)", n)
	}
	if got := readFile(t, f.lockPath); got != lock {
		t.Fatalf("a reload rewrote mockly.lock:\n%s", got)
	}
}

// TestStartFailsOnPackMissingItsEntrypoint is the regression test for a
// damaged cache entry (entrypoint gone) being served as an empty pack.
func TestStartFailsOnPackMissingItsEntrypoint(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustStart(pack.InstallOptions{})

	root, err := pack.PacksRoot()
	if err != nil {
		t.Fatal(err)
	}
	entrypoints, _ := filepath.Glob(filepath.Join(root, "*", "mockly.yaml"))
	if len(entrypoints) != 1 {
		t.Fatalf("cached entrypoints = %v", entrypoints)
	}
	if err := os.Remove(entrypoints[0]); err != nil {
		t.Fatal(err)
	}
	_, err = f.start(pack.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "team/api:1.0.0") || !strings.Contains(err.Error(), "mockly cache clean") {
		t.Fatalf("err = %v, want the pack named and `mockly cache clean` suggested", err)
	}
}

// TestFrozenStartVerifiesCachedPack is the regression test for
// --frozen-lockfile trusting whatever sat in the cache: a cached pack that
// no longer matches what was downloaded must fail a frozen start.
func TestFrozenStartVerifiesCachedPack(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustStart(pack.InstallOptions{})
	f.requests.Store(0)
	f.mustStart(pack.InstallOptions{Mode: pack.ModeFrozen})
	if n := f.requests.Load(); n != 0 {
		t.Fatalf("a warm frozen start made %d registry request(s)", n)
	}

	root, err := pack.PacksRoot()
	if err != nil {
		t.Fatal(err)
	}
	entrypoints, _ := filepath.Glob(filepath.Join(root, "*", "mockly.yaml"))
	if len(entrypoints) != 1 {
		t.Fatalf("cached entrypoints = %v", entrypoints)
	}
	writeTestFile(t, entrypoints[0], strings.ReplaceAll(readFile(t, entrypoints[0]), "/x", "/tampered"))

	_, err = f.start(pack.InstallOptions{Mode: pack.ModeFrozen})
	if err == nil || !strings.Contains(err.Error(), "team/api:1.0.0") || !strings.Contains(err.Error(), "mockly cache clean") {
		t.Fatalf("err = %v, want the pack named and `mockly cache clean` suggested", err)
	}
}
