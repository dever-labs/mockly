package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

// watched starts watchConfig on path (as started from the config that is
// there now) and returns a counter of applied reloads.
func watched(t *testing.T, path string, frozen bool) *atomic.Int64 {
	t.Helper()
	return &startWatching(t, path, frozen).applied
}

// settles reports the number of applied reloads once no more can be on the
// way (the debounce is 200ms).
func settles(applied *atomic.Int64) int64 {
	time.Sleep(700 * time.Millisecond)
	return applied.Load()
}

func waitFor(t *testing.T, applied *atomic.Int64, n int64, what string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute) // generous: CI machines stall
	for applied.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%s: %d reload(s) applied, want %d", what, applied.Load(), n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestWatchIgnoresFilesTheConfigIsNotLoadedFrom is the regression test for
// --watch reloading on any event in the config's directory: an unrelated
// file, output redirected into the directory (which made it loop), another
// process's temp files.
func TestWatchIgnoresFilesTheConfigIsNotLoadedFrom(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "mockly.yaml", "include: [\"extra/*.yaml\"]\nprotocols:\n  http:\n    enabled: true\n    port: 8080\n")
	if err := os.Mkdir(filepath.Join(dir, "extra"), 0o755); err != nil {
		t.Fatal(err)
	}
	mock := func(id string) string {
		return "protocols:\n  http:\n    mocks:\n      - id: " + id + "\n        request: {method: GET, path: /" + id + "}\n        response: {status: 200}\n"
	}
	writeFile(t, filepath.Join(dir, "extra"), "a.yaml", mock("a"))
	applied := watched(t, path, false)

	// None of these is a file the config is loaded from.
	out, err := os.Create(filepath.Join(dir, "server.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close() //nolint:errcheck
	for i := 0; i < 20; i++ {
		if _, err := out.WriteString("→ Config reloaded\n"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	writeFile(t, dir, "unrelated.txt", "x")
	writeFile(t, dir, "notes.yaml", "not: included\n")
	writeFile(t, dir, ".mockly.lock.tmp-123", "x")
	writeFile(t, dir, "mockly.yaml~", "x")
	writeFile(t, dir, "mockly.lock", "") // a project without packs never reads it
	writeFile(t, filepath.Join(dir, "extra"), "readme.md", "x")
	writeFile(t, filepath.Join(dir, "extra"), ".b.yaml.tmp-9", "x")
	if n := settles(applied); n != 0 {
		t.Fatalf("%d reload(s) applied for files the config is not loaded from", n)
	}

	// The files it is loaded from still do: an included file edited, a new
	// file the include glob now matches, and the main config.
	writeFile(t, filepath.Join(dir, "extra"), "a.yaml", mock("a2"))
	waitFor(t, applied, 1, "edit of an included file")
	if n := settles(applied); n != 1 {
		t.Fatalf("%d reloads for one edit, want 1 (debounced)", n)
	}
	writeFile(t, filepath.Join(dir, "extra"), "b.yaml", mock("b"))
	waitFor(t, applied, 2, "new file matching the include glob")
	settles(applied)
	writeFile(t, dir, "mockly.yaml", "include: [\"extra/*.yaml\"]\nprotocols:\n  http:\n    enabled: true\n    port: 8080\n# edited\n")
	waitFor(t, applied, 3, "edit of the main config")
}

// TestWatchReloadsOnLockChange: with packs declared, mockly.lock is one of
// the files the effective config is loaded from.
func TestWatchReloadsOnLockChange(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustStart(pack.InstallOptions{})
	applied := watched(t, f.cfgPath, false)

	writeTestFile(t, f.lockPath, readFile(t, f.lockPath)+"# reviewed\n")
	waitFor(t, applied, 1, "edit of mockly.lock")
}

// TestWatchReloadAfterFrozenStartStaysFrozen is the regression test for a
// --watch reload dropping the guarantee of the --frozen-lockfile start it
// belongs to: reloads ran in locked mode, so a cached pack modified after
// the start was served, and a drifted lock was not reported as one.
func TestWatchReloadAfterFrozenStartStaysFrozen(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustRun(fetchCmd)
	f.mustStart(pack.InstallOptions{Mode: pack.ModeFrozen})
	if _, err := testReload(t, f.cfgPath, true); err != nil {
		t.Fatalf("frozen reload of an untouched project: %v", err)
	}

	entrypoint := cachedEntrypoint(t)
	writeTestFile(t, entrypoint, strings.ReplaceAll(readFile(t, entrypoint), "team/api:1.0.0", "tampered"))
	f.requests.Store(0)
	_, err := testReload(t, f.cfgPath, true)
	if err == nil || !strings.Contains(err.Error(), "is not what mockly.lock pins as") {
		t.Fatalf("frozen reload of a tampered cache: err = %v, want the pack refused", err)
	}
	if n := f.requests.Load(); n != 0 {
		t.Fatalf("a reload made %d registry request(s)", n)
	}
	// (A reload after a plain start does not re-verify: that is the
	// difference being remembered.)
	if cfg, err := testReload(t, f.cfgPath, false); err != nil || cfg.Protocols.HTTP.Mocks[0].Response.Body.Literal != "tampered" {
		t.Fatalf("non-frozen reload: %v", err)
	}

	// Through the watcher itself: the reload is not applied.
	applied := watched2(t, f.cfgPath, true)
	writeTestFile(t, f.cfgPath, readFile(t, f.cfgPath)+"# edited\n")
	if n := settles(applied); n != 0 {
		t.Fatalf("a frozen watcher applied a reload over a tampered cache (%d)", n)
	}
}

// watched2 is watched for a project whose current state no longer loads:
// the instance is taken to be running an empty config.
func watched2(t *testing.T, path string, frozen bool) *atomic.Int64 {
	t.Helper()
	return &startWatchingFrom(t, path, &config.Config{}, frozen).applied
}

// TestWatchDoesNotApplyAReloadThatChangesListeners is the regression test
// for a reload that changes what Mockly listens on being half-applied: after
// removing the pack that supplied the HTTP default port, the other pack's
// mocks moved to the default listener while the servers kept the old ports,
// so its port answered "no mock matched" until a restart.
func TestWatchDoesNotApplyAReloadThatChangesListeners(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/a:1.0.0\n  - ref: HOST/team/b:1.0.0\n")
	f.publishConfig("team/a:1.0.0", testHTTP("8080", "a GET /a"))
	f.publishConfig("team/b:1.0.0", testHTTP("9000", "b GET /b"))
	running := f.mustStart(pack.InstallOptions{})
	if got := servedBy(t, running, 9000, "GET", "/b"); got != "b" {
		t.Fatalf("GET /b on 9000 served by %q", got)
	}

	w := startWatchingFrom(t, f.cfgPath, running, false)
	applied := &w.applied

	// An edit that keeps the listeners is applied...
	writeTestFile(t, f.cfgPath, readFile(t, f.cfgPath)+"# edited\n")
	waitFor(t, applied, 1, "an edit that keeps the listeners")
	settles(applied)

	// ... dropping pack a is not: b would now own the default port.
	writeTestFile(t, f.cfgPath, "packs:\n  - ref: "+f.host+"/team/b:1.0.0\n")
	w.waitOutput(&w.stderr, "needs a restart")
	if n := settles(applied); n != 1 {
		t.Fatalf("%d reloads applied, want the listener-changing one refused", n)
	}
	w.stop()
	stderr := w.stderr.String()
	if !strings.Contains(stderr, "needs a restart") || !strings.Contains(stderr, "http on :8080") || !strings.Contains(stderr, `http listener "pack-b" on :9000`) {
		t.Fatalf("stderr = %q, want the reload reported as needing a restart, naming the ports", stderr)
	}

	// The comparison itself.
	reloaded, err := testReload(t, f.cfgPath, false)
	if err != nil {
		t.Fatal(err)
	}
	if why := restartNeeded(running, reloaded.Config); !strings.Contains(why, "no longer used: http listener \"pack-b\" on :9000, http on :8080") || !strings.Contains(why, "new: http on :9000") {
		t.Fatalf("restartNeeded = %q", why)
	}
	if why := restartNeeded(running, running); why != "" {
		t.Fatalf("restartNeeded(same) = %q", why)
	}
}

// TestWatchRefusesALockCaughtMidWrite: mockly's own lock writers hold the
// lock file's lock, but another tool (an editor, a `git checkout`) can leave
// mockly.lock half-written at the moment a reload reads it. That reload is
// refused with the damaged-lock message — the previous config keeps
// serving — and once the lock is whole again the next reload goes through.
func TestWatchRefusesALockCaughtMidWrite(t *testing.T) {
	for _, frozen := range []bool{false, true} {
		t.Run(fmt.Sprintf("frozen=%v", frozen), func(t *testing.T) {
			f := newPackFixture(t, "protocols:\n  http:\n    enabled: true\n    port: 8080\npacks:\n  - ref: HOST/team/api:^1.0.0\n")
			f.publish("team/api:1.0.0", "/x")
			f.mustRun(fetchCmd)
			good := readFile(t, f.lockPath)
			w := startWatching(t, f.cfgPath, frozen)

			for i, cut := range []string{good[:len(good)/2], good[:strings.Index(good, "end: true")], ""} {
				writeTestFile(t, f.lockPath, cut)
				want := "keeping previous config: pack: " + f.lockPath
				deadline := time.Now().Add(time.Minute)
				for strings.Count(w.stderr.String(), want) < i+1 {
					if time.Now().After(deadline) {
						t.Fatalf("cut %d: stderr = %q, want %q", i, w.stderr.String(), want)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			if !strings.Contains(w.stderr.String(), "restore it from version control, or delete it and run `mockly fetch`") {
				t.Fatalf("stderr = %q, want the way to recover", w.stderr.String())
			}
			if n := w.settled(); n != 0 {
				t.Fatalf("%d reload(s) applied over a damaged lock", n)
			}
			writeTestFile(t, f.lockPath, good)
			w.waitApplied(1, "the lock whole again")
		})
	}
}

// TestReloadRefusesAChangeOfAllow is the regression test for a pack's
// allow: list being applied by a --watch reload: a running instance gained
// (or lost) capabilities — webhooks, the local network, SNMP traps, global
// faults — on an edit, with nothing recording what had been granted. Now a
// change of allow: needs a restart. Capabilities are the consumer's local
// policy, not part of the pinned artefact: mockly.lock does not record
// them, so changing them is no drift and a frozen load accepts it.
func TestReloadRefusesAChangeOfAllow(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustRun(fetchCmd)
	lock := readFile(t, f.lockPath)
	load := func(allow string) *loadedConfig {
		t.Helper()
		writeTestFile(t, f.cfgPath, "packs:\n  - ref: "+f.host+"/team/api:1.0.0\n"+allow)
		cfg, err := testReload(t, f.cfgPath, true)
		if err != nil {
			t.Fatalf("allow %q: a frozen load refused it: %v", allow, err)
		}
		t.Cleanup(func() { cfg.Close() }) //nolint:errcheck,gosec // test
		return cfg
	}
	none := load("")
	webhooks := load("    allow: [webhooks]\n")
	both := load("    allow: [local-network, webhooks]\n")
	reordered := load("    allow: [webhooks, local-network, webhooks]\n")
	for _, tc := range []struct {
		name          string
		running, next *loadedConfig
		want          string
	}{
		{"granted", none, webhooks, "packs[" + f.host + "/team/api].allow"},
		{"widened", webhooks, both, "packs[" + f.host + "/team/api].allow"},
		{"withdrawn", both, none, "packs[" + f.host + "/team/api].allow"},
		{"same, in another order", both, reordered, ""},
		{"unchanged", webhooks, webhooks, ""},
	} {
		why := restartNeeded(tc.running.Config, tc.next.Config)
		if tc.want == "" && why != "" || tc.want != "" && !strings.Contains(why, tc.want) {
			t.Errorf("%s: restartNeeded = %q, want %q", tc.name, why, tc.want)
		}
	}
	if got := readFile(t, f.lockPath); got != lock {
		t.Fatalf("mockly.lock changed:\n%s", got)
	}
}

// TestWatchKeepsTheLockWatchedWhileTheConfigDoesNotLoad: an edit that adds
// packs: with a mistake in it leaves a config that cannot be loaded, so
// nobody can say whether it reads mockly.lock — the fix may well come with
// a `mockly fetch` that writes it. The lock is watched meanwhile.
func TestWatchKeepsTheLockWatchedWhileTheConfigDoesNotLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mockly.yaml")
	writeTestFile(t, path, watchedHTTP)
	prev, err := resolveWatch(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	lock := absClean(filepath.Join(dir, pack.LockFileName))
	if slices.Contains(prev.content, lock) {
		t.Fatalf("fixture: a config without packs: watches %s", lock)
	}
	writeTestFile(t, path, watchedHTTP+"packs:\n  - ref: [not, a, ref\n")
	now, err := resolveWatch(path, prev)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(now.content, lock) || !now.direct[lock] {
		t.Fatalf("while the config does not load, the watched files are %v: not %s", now.content, lock)
	}
}
