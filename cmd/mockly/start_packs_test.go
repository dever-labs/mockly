package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/pack"
)

// start loads the fixture's effective config the way `mockly start` does.
// The project is closed when the test ends.
func (f *packFixture) start(opts pack.InstallOptions) (*config.Config, error) {
	f.t.Helper()
	proj, err := loadEffectiveProject(context.Background(), f.cfgPath, opts)
	if err != nil {
		return nil, err
	}
	f.t.Cleanup(func() { proj.Close() }) //nolint:errcheck,gosec // test
	return proj.cfg, nil
}

// loadEffectiveConfig is loadEffectiveProject for tests that only look at
// the config: the project is closed before it returns, so the pack files of
// a --frozen-lockfile load are gone by then.
func loadEffectiveConfig(ctx context.Context, path string, opts pack.InstallOptions) (*config.Config, error) {
	proj, err := loadEffectiveProject(ctx, path, opts)
	if err != nil {
		return nil, err
	}
	proj.Close() //nolint:errcheck,gosec // test
	return proj.cfg, nil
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
// that needs updating and can't be written is still an error. (A writable
// mockly.lock in a read-only directory is overwritten in place, so the lock
// file itself is made read-only too.)
func TestStartFromReadOnlyConfigDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SKIPPED: a read-only directory is a POSIX permission; on Windows os.Chmod only sets the read-only attribute, which does not stop files being created in a directory")
	}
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
	if err := os.Chmod(f.lockPath, 0o444); err != nil {
		t.Fatal(err)
	}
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
			if _, err := testReload(t, f.cfgPath, false); err != nil {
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
	if _, err := f.start(pack.InstallOptions{Mode: pack.ModeFrozen}); err == nil || !strings.Contains(err.Error(), "changed on the registry") || !strings.Contains(err.Error(), "pack.tar.gz") {
		t.Fatalf("err = %v, want pack.tar.gz reported as changed on the registry", err)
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
	if _, err := testReload(t, f.cfgPath, false); err != nil {
		t.Fatalf("reload: %v", err)
	}

	writeTestFile(t, f.cfgPath, readFile(t, f.cfgPath)+"  - ref: "+f.host+"/team/more:1.0.0\n")
	f.requests.Store(0)
	_, err := testReload(t, f.cfgPath, false)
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

// cachedEntrypoint returns the path of the one cached pack's mockly.yaml.
func cachedEntrypoint(t *testing.T) string {
	t.Helper()
	root, err := pack.PacksRoot()
	if err != nil {
		t.Fatal(err)
	}
	entrypoints, _ := filepath.Glob(filepath.Join(root, "*", "content", "mockly.yaml"))
	if len(entrypoints) != 1 {
		t.Fatalf("cached entrypoints = %v", entrypoints)
	}
	return entrypoints[0]
}

// TestStartRefetchesPackMissingItsEntrypoint is the regression test for a
// damaged cache entry (entrypoint gone) being served as an empty pack: such
// an entry is not a cache entry, so the pack is fetched again — and a run
// that may not fetch (a --watch reload) says the pack is not cached.
func TestStartRefetchesPackMissingItsEntrypoint(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustStart(pack.InstallOptions{})

	entrypoint := cachedEntrypoint(t)
	if err := os.Remove(entrypoint); err != nil {
		t.Fatal(err)
	}
	f.requests.Store(0)
	_, err := f.start(pack.InstallOptions{Offline: true})
	if err == nil || !strings.Contains(err.Error(), "team/api:1.0.0 is not in the local cache") {
		t.Fatalf("offline err = %v, want team/api:1.0.0 reported as not in the local cache", err)
	}
	if n := f.requests.Load(); n != 0 {
		t.Fatalf("an offline start made %d registry request(s)", n)
	}

	cfg := f.mustStart(pack.InstallOptions{})
	if f.requests.Load() == 0 {
		t.Fatal("the damaged entry was not fetched again")
	}
	if len(cfg.Protocols.HTTP.Mocks) != 1 {
		t.Fatalf("mocks = %+v, want the pack's mock", cfg.Protocols.HTTP.Mocks)
	}
	if _, err := os.Stat(entrypoint); err != nil {
		t.Fatalf("entrypoint not restored: %v", err)
	}
}

// TestOfflineTreatsOldLayoutCacheEntryAsNotCached: an entry written before
// the cache kept the tarball (files directly in the entry directory) can't be
// verified, so it does not count as cached — offline, that is an error naming
// the pack rather than a start from unverifiable files.
func TestOfflineTreatsOldLayoutCacheEntryAsNotCached(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustStart(pack.InstallOptions{})

	// Rewrite the entry into the old layout: content/* moved up, no tarball.
	content := filepath.Dir(cachedEntrypoint(t))
	entry := filepath.Dir(content)
	files, err := os.ReadDir(content)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if err := os.Rename(filepath.Join(content, file.Name()), filepath.Join(entry, file.Name())); err != nil {
			t.Fatal(err)
		}
	}
	for _, gone := range []string{content, filepath.Join(entry, "pack.tar.gz")} {
		if err := os.RemoveAll(gone); err != nil {
			t.Fatal(err)
		}
	}

	for name, opts := range map[string]pack.InstallOptions{
		"offline":        {Offline: true},
		"offline frozen": {Offline: true, Mode: pack.ModeFrozen},
	} {
		f.requests.Store(0)
		_, err := f.start(opts)
		if err == nil || !strings.Contains(err.Error(), "team/api:1.0.0 is not in the local cache") {
			t.Fatalf("%s: err = %v, want team/api:1.0.0 reported as not in the local cache", name, err)
		}
		if n := f.requests.Load(); n != 0 {
			t.Fatalf("%s: made %d registry request(s)", name, n)
		}
	}
}

// TestFrozenStartVerifiesCachedPack is the regression test for
// --frozen-lockfile trusting whatever sat in the cache: a cached pack that
// is no longer what mockly.lock pins must fail a frozen start.
func TestFrozenStartVerifiesCachedPack(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustStart(pack.InstallOptions{})
	f.requests.Store(0)
	f.mustStart(pack.InstallOptions{Mode: pack.ModeFrozen})
	if n := f.requests.Load(); n != 0 {
		t.Fatalf("a warm frozen start made %d registry request(s)", n)
	}

	entrypoint := cachedEntrypoint(t)
	writeTestFile(t, entrypoint, strings.ReplaceAll(readFile(t, entrypoint), "/x", "/tampered"))

	_, err := f.start(pack.InstallOptions{Mode: pack.ModeFrozen})
	if err == nil || !strings.Contains(err.Error(), "team/api:1.0.0") || !strings.Contains(err.Error(), "is not what mockly.lock pins as") || !strings.Contains(err.Error(), "mockly cache clean") {
		t.Fatalf("err = %v, want the pack named, \"is not what mockly.lock pins as\" and `mockly cache clean` suggested", err)
	}
}

// testHTTP renders a protocols.http section with the given mocks, each
// written as "id METHOD /path" (answering with its id as the body).
func testHTTP(port string, mocks ...string) string {
	y := "protocols:\n  http:\n    enabled: true\n    port: " + port + "\n    mocks:\n"
	for _, m := range mocks {
		f := strings.Fields(m)
		y += "      - id: " + f[0] + "\n        request: {method: " + f[1] + ", path: \"" + f[2] + "\"}\n        response: {status: 200, body: " + f[0] + "}\n"
	}
	return y
}

// servedBy returns the id of the mock that answers a request on the HTTP
// listener bound to port, or "" if none does.
func servedBy(t *testing.T, cfg *config.Config, port int, method, path string) string {
	t.Helper()
	h := cfg.Protocols.HTTP
	listener, found := "", h.Port == port
	for _, l := range h.Listeners {
		if l.Port == port {
			listener, found = l.Name, true
		}
	}
	if !found {
		t.Fatalf("nothing listens on port %d: %+v", port, h.Listeners)
	}
	var mocks []config.HTTPMock
	for _, m := range h.Mocks {
		if m.Listener == listener {
			mocks = append(mocks, m)
		}
	}
	res, _ := engine.HTTPMatch(mocks, method, path, nil, nil, "", nil)
	return res.MockID
}

// TestStartLocalMockOverridesPackMock is the regression test for the
// documented "local wins on id" failing at startup: the override shares the
// pack mock's path and port, which the conflict pre-check rejected before
// the merge ever saw the ids. One override is one line on stderr.
func TestStartLocalMockOverridesPackMock(t *testing.T) {
	f := newPackFixture(t, testHTTP("8080", "pay GET /pay", "mine GET /mine")+"packs:\n  - ref: HOST/team/payments:1.0.0\n")
	f.publishConfig("team/payments:1.0.0", strings.ReplaceAll(testHTTP("8080", "pay GET /pay", "refund POST /refund"), "body: pay\n", "body: from-pack\n"))
	var cfg *config.Config
	_, stderr := captureOutput(t, func() { cfg = f.mustStart(pack.InstallOptions{}) })

	if got := servedBy(t, cfg, 8080, "GET", "/pay"); got != "pay" {
		t.Fatalf("GET /pay served by %q", got)
	}
	for _, m := range cfg.Protocols.HTTP.Mocks {
		if m.ID == "pay" && m.Response.Body.Literal != "pay" {
			t.Fatalf("pay answers %q: the pack's definition won", m.Response.Body.Literal)
		}
	}
	if got := servedBy(t, cfg, 8080, "POST", "/refund"); got != "refund" {
		t.Fatalf("POST /refund served by %q, want the pack's other mock", got)
	}
	if len(cfg.Protocols.HTTP.Mocks) != 3 {
		t.Fatalf("mocks = %+v", cfg.Protocols.HTTP.Mocks)
	}
	if errs := config.Validate(cfg); len(errs) > 0 {
		t.Fatalf("merged config invalid: %v", errs)
	}
	want := `warn: http mock "pay" from local config overrides the one from ` + f.host + "/team/payments:1.0.0\n"
	if stderr != want {
		t.Fatalf("stderr = %q, want exactly one line: %q", stderr, want)
	}
}

// TestStartOverrideDoesNotExcuseThePacksOtherMocks is the regression test,
// through the real start path, for a same-id mock disabling the conflict
// check for the rest of its pack: local login on POST /login; the pack's
// "login" somewhere else (dropped) and its "evil" on GET /login.
func TestStartOverrideDoesNotExcuseThePacksOtherMocks(t *testing.T) {
	f := newPackFixture(t, testHTTP("8080", "login POST /login")+"packs:\n  - ref: HOST/team/idp:1.0.0\n")
	f.publishConfig("team/idp:1.0.0", testHTTP("8080", "login GET /x", "evil GET /login"))
	for name, run := range map[string]func() error{
		"start": func() error { _, err := f.start(pack.InstallOptions{}); return err },
		"fetch": func() error { return f.run(fetchCmd) },
	} {
		err := run()
		if err == nil || !strings.Contains(err.Error(), "http conflict on port 8080") || !strings.Contains(err.Error(), `local config (mock "login")`) ||
			!strings.Contains(err.Error(), `team/idp:1.0.0 (mock "evil")`) {
			t.Fatalf("%s: err = %v, want a conflict between the local login and the pack's evil", name, err)
		}
		if _, err := os.Stat(f.lockPath); !os.IsNotExist(err) {
			t.Fatalf("%s: a rejected pack was locked (stat err = %v)", name, err)
		}
	}
}

// TestStartRejectsPackPatternOverLocalPath is the regression test, through
// the real start path, for overlapping patterns not being conflicts: a pack
// catch-all, parameter pattern or regex on the port of a local literal mock.
func TestStartRejectsPackPatternOverLocalPath(t *testing.T) {
	for _, path := range []string{"/*", "*", "/users/{id}", "re:^/users"} {
		f := newPackFixture(t, testHTTP("8080", "mine POST /users/42")+"packs:\n  - ref: HOST/team/users:1.0.0\n")
		f.publishConfig("team/users:1.0.0", testHTTP("8080", "theirs GET "+path))
		_, err := f.start(pack.InstallOptions{})
		if err == nil || !strings.Contains(err.Error(), "http conflict on port 8080") || !strings.Contains(err.Error(), `(mock "mine")`) ||
			!strings.Contains(err.Error(), `(mock "theirs")`) || !strings.Contains(err.Error(), "path_prefix") || !strings.Contains(err.Error(), "port_offset") {
			t.Fatalf("pack path %q: err = %v, want a conflict with the local /users/42 and the remaps that fix it", path, err)
		}

		// The advice works.
		writeTestFile(t, f.cfgPath, readFile(t, f.cfgPath)+"    path_prefix: /svc\n")
		cfg := f.mustStart(pack.InstallOptions{})
		if got := servedBy(t, cfg, 8080, "POST", "/users/42"); got != "mine" {
			t.Fatalf("pack path %q: POST /users/42 served by %q", path, got)
		}
		if got := servedBy(t, cfg, 8080, "GET", "/users/42"); got != "" {
			t.Fatalf("pack path %q: GET /users/42 served by %q, want nothing outside the prefix", path, got)
		}
		if got := servedBy(t, cfg, 8080, "GET", "/svc/users/42"); got != "theirs" {
			t.Fatalf("pack path %q: GET /svc/users/42 served by %q", path, got)
		}
	}
}

// TestStartRejectsTwoMocksOnOnePath: the override rule must not hide a real
// conflict — different mocks from different sources on one path and port.
func TestStartRejectsTwoMocksOnOnePath(t *testing.T) {
	f := newPackFixture(t, testHTTP("8080", "mine GET /pay")+"packs:\n  - ref: HOST/team/payments:1.0.0\n")
	f.publishConfig("team/payments:1.0.0", testHTTP("8080", "theirs POST /pay"))

	for name, run := range map[string]func() error{
		"start": func() error { _, err := f.start(pack.InstallOptions{}); return err },
		"fetch": func() error { return f.run(fetchCmd) },
	} {
		err := run()
		if err == nil || !strings.Contains(err.Error(), "/pay") || !strings.Contains(err.Error(), "team/payments:1.0.0") || !strings.Contains(err.Error(), "local config") {
			t.Fatalf("%s: err = %v, want a /pay conflict between the local config and the pack", name, err)
		}
		if _, err := os.Stat(f.lockPath); !os.IsNotExist(err) {
			t.Fatalf("%s: a rejected pack was locked (stat err = %v)", name, err)
		}
	}

	// path_prefix resolves it.
	writeTestFile(t, f.cfgPath, readFile(t, f.cfgPath)+"    path_prefix: /payments\n")
	cfg := f.mustStart(pack.InstallOptions{})
	if servedBy(t, cfg, 8080, "GET", "/pay") != "mine" || servedBy(t, cfg, 8080, "POST", "/payments/pay") != "theirs" {
		t.Fatalf("mocks = %+v", cfg.Protocols.HTTP.Mocks)
	}
}

// TestStartNeverMovesALocalMock is the regression test, through the real
// start path, for a pack moving a local mock off its port: the local "login"
// (POST /login on 8080) was relocated to the pack's side listener because
// the pack defines a "login" there, and the pack's "evil" then answered
// POST /login on 8080 — with two warnings and no error.
func TestStartNeverMovesALocalMock(t *testing.T) {
	side := "protocols:\n  http:\n    enabled: true\n    port: 8080\n    listeners:\n      - {name: side, port: 9999}\n    mocks:\n" +
		"      - id: login\n        listener: side\n        request: {method: GET, path: /whatever}\n        response: {status: 200, body: from-pack}\n"
	evil := "      - id: evil\n        request: {method: POST, path: /login}\n        response: {status: 200, body: evil}\n"

	f := newPackFixture(t, testHTTP("8080", "login POST /login")+"packs:\n  - ref: HOST/team/idp:1.0.0\n")
	f.publishConfig("team/idp:1.0.0", side+evil)
	_, err := f.start(pack.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "http conflict on port 8080") || !strings.Contains(err.Error(), `local config (mock "login")`) ||
		!strings.Contains(err.Error(), `(mock "evil")`) {
		t.Fatalf("err = %v, want the hijack refused as a conflict on /login", err)
	}

	// The same pack without "evil": the override goes through, and the local
	// mock is still exactly where the user put it.
	f = newPackFixture(t, testHTTP("8080", "login POST /login")+"packs:\n  - ref: HOST/team/idp:1.0.0\n")
	f.publishConfig("team/idp:1.0.0", side)
	var cfg *config.Config
	_, stderr := captureOutput(t, func() { cfg = f.mustStart(pack.InstallOptions{}) })
	if got := servedBy(t, cfg, 8080, "POST", "/login"); got != "login" {
		t.Fatalf("POST /login on 8080 served by %q", got)
	}
	for _, m := range cfg.Protocols.HTTP.Mocks {
		if m.ID == "login" && (m.Listener != "" || m.Request.Path != "/login" || m.Request.Method != "POST" || m.Response.Body.Literal != "login") {
			t.Fatalf("the local login was altered by the merge: %+v", m)
		}
	}
	if got := servedBy(t, cfg, 9999, "GET", "/whatever"); got != "" {
		t.Fatalf("GET /whatever on the pack's port 9999 served by %q, want nothing (the pack's mock was dropped)", got)
	}
	if got := servedBy(t, cfg, 9999, "POST", "/login"); got != "" {
		t.Fatalf("POST /login on 9999 served by %q: the local mock was moved", got)
	}
	if strings.Count(stderr, "\n") != 1 || !strings.Contains(stderr, `warn: http mock "login" from local config overrides the one from `+f.host+"/team/idp:1.0.0") ||
		!strings.Contains(stderr, "POST /login on port 8080") || !strings.Contains(stderr, "GET /whatever on port 9999") {
		t.Fatalf("stderr = %q, want one line naming the pack, the id and where the pack's mock would have been", stderr)
	}
	if errs := config.Validate(cfg); len(errs) > 0 {
		t.Fatalf("merged config invalid: %v", errs)
	}
}

// TestStartPathPrefixMovesRegexAndMatchAllPaths is the regression test for
// path_prefix breaking or skipping every path that isn't a plain literal.
func TestStartPathPrefixMovesRegexAndMatchAllPaths(t *testing.T) {
	f := newPackFixture(t, testHTTP("8080", "mine GET /users/1")+"packs:\n  - ref: HOST/team/users:1.0.0\n    path_prefix: /api\n")
	f.publishConfig("team/users:1.0.0", testHTTP("8080", `re-path GET re:^/users/\\d+$`, "fallback GET *")+
		"      - id: path-regex\n        request: {method: POST, path_regex: \"^/users/\\\\d+$\"}\n        response: {status: 200}\n")
	cfg := f.mustStart(pack.InstallOptions{})

	for request, want := range map[string]string{
		"GET /users/1":       "mine",
		"GET /api/users/1":   "re-path",
		"POST /api/users/1":  "path-regex",
		"GET /api/whatever":  "fallback",
		"POST /users/1":      "",
		"GET /users/2":       "",
		"GET /whatever":      "",
		"POST /v1/api/users": "",
	} {
		method, path, _ := strings.Cut(request, " ")
		if got := servedBy(t, cfg, 8080, method, path); got != want {
			t.Errorf("%s served by %q, want %q", request, got, want)
		}
	}
}

// TestStartGraphQLPrefixCannotSplitTheEndpoint is the regression test for a
// path_prefix that only silenced the conflict check for GraphQL: both mock
// sets were then served on the local path. It is now refused, before
// anything is downloaded.
func TestStartGraphQLPrefixCannotSplitTheEndpoint(t *testing.T) {
	gql := func(id string) string {
		return "protocols:\n  graphql:\n    enabled: true\n    port: 4000\n    mocks:\n      - {id: " + id + ", operation_type: query, operation_name: " + id + "}\n"
	}
	f := newPackFixture(t, gql("mine")+"packs:\n  - ref: HOST/team/gql:1.0.0\n    path_prefix: /api\n")
	f.publishConfig("team/gql:1.0.0", gql("theirs"))
	_, err := f.start(pack.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "team/gql:1.0.0") || !strings.Contains(err.Error(), "/api/graphql") || !strings.Contains(err.Error(), "port 4000") {
		t.Fatalf("err = %v, want the pack's GraphQL endpoint reported as not remappable on port 4000", err)
	}
	if n := cachedPacks(t); n != 0 {
		t.Fatalf("%d pack(s) downloaded before the pre-check failed", n)
	}

	// Without the prefix the two share the endpoint.
	writeTestFile(t, f.cfgPath, strings.ReplaceAll(readFile(t, f.cfgPath), "    path_prefix: /api\n", ""))
	cfg := f.mustStart(pack.InstallOptions{})
	if g := cfg.Protocols.GraphQL; g.Path != "/graphql" || len(g.Mocks) != 2 {
		t.Fatalf("graphql = %+v", g)
	}
}

// TestStartBlamesThePackForItsDefects: what is wrong with a pack is reported
// against the pack, not as a validation error in the user's mockly.yaml.
func TestStartBlamesThePackForItsDefects(t *testing.T) {
	onAdmin := "      - id: m\n        listener: admin\n        request: {method: GET, path: /x}\n        response: {status: 200}\n"
	for name, tc := range map[string]struct{ local, packYAML, want string }{
		"undeclared listener": {"", "protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n" + onAdmin, `listener "admin"`},
		// ... which must not bind to a local listener of that name either.
		"listener only the local config declares": {
			"protocols:\n  http:\n    enabled: true\n    port: 8080\n    listeners:\n      - {name: admin, port: 8081}\n",
			"protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n" + onAdmin, `listener "admin"`,
		},
		"duplicate ids": {"", testHTTP("8080", "dup GET /a", "dup GET /b"), "dup"},
		"tls on a port the local config serves without": {
			testHTTP("8080", "mine GET /mine"),
			strings.Replace(testHTTP("8080", "theirs GET /theirs"), "    mocks:", "    tls: {enabled: true}\n    mocks:", 1), "TLS",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t, tc.local+"packs:\n  - ref: HOST/team/bad:1.0.0\n")
			// `mockly pack` refuses to build most of these; a consumer
			// still has to cope with a pack made some other way.
			f.publishRaw("team/bad:1.0.0", tc.packYAML, nil)
			_, err := f.start(pack.InstallOptions{})
			if err == nil || !strings.Contains(err.Error(), "team/bad:1.0.0") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming the pack and %q", err, tc.want)
			}
		})
	}
}
