package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestUpdateNamedPacks: `mockly update <ref>` moves only the packs named,
// refuses one that isn't declared, and reports what each pack did.
func TestUpdateNamedPacks(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:^1.0.0\n  - ref: HOST/team/web:^1.0.0\n")
	f.publish("team/api:1.0.0", "/api")
	f.publish("team/web:1.0.0", "/web")
	f.mustRun(fetchCmd)
	f.publish("team/api:1.1.0", "/api")
	f.publish("team/web:1.1.0", "/web")
	lockBefore := readFile(t, f.lockPath)

	// Not declared, or not a reference at all: an error, and the lock as it was.
	for arg, want := range map[string]string{
		f.host + "/team/other": f.host + "/team/other is not declared in the packs: list of " + f.cfgPath,
		"team/api":             "/team/api is not declared", // no host: the default registry's, not this one
		"not a ref!":           "",
	} {
		var err error
		stdout, _ := captureOutput(t, func() { err = f.run(updateCmd, arg) })
		if err == nil || (want != "" && !strings.Contains(err.Error(), want)) {
			t.Errorf("update %q: err = %v, want %q", arg, err, want)
		}
		if stdout != "" {
			t.Errorf("update %q printed %q before failing", arg, stdout)
		}
	}
	if got := readFile(t, f.lockPath); got != lockBefore {
		t.Fatalf("a refused update changed mockly.lock:\n%s", got)
	}

	// Only team/api moves; team/web is reported up to date at its pin.
	var err error
	stdout, _ := captureOutput(t, func() { err = f.run(updateCmd, f.host+"/team/api") })
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "update team/api", stdout,
		"  "+f.host+"/team/api ^1.0.0: 1.0.0 → 1.1.0\n",
		"  "+f.host+"/team/web ^1.0.0: 1.0.0 (up to date)\n")
	if e := f.locked("team/api"); e == nil || e.ResolvedTag != "1.1.0" {
		t.Fatalf("team/api lock entry = %+v, want 1.1.0", e)
	}
	if e := f.locked("team/web"); e == nil || e.ResolvedTag != "1.0.0" {
		t.Fatalf("team/web lock entry = %+v, want it left at 1.0.0", e)
	}

	// A pack declared since the last run is "(new)"; the others are unchanged.
	f.publish("team/new:2.0.0", "/new")
	writeTestFile(t, f.cfgPath, readFile(t, f.cfgPath)+"  - ref: "+f.host+"/team/new\n")
	stdout, _ = captureOutput(t, func() { err = f.run(updateCmd) })
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, "update all", stdout,
		"  "+f.host+"/team/api ^1.0.0: 1.1.0 (up to date)\n",
		"  "+f.host+"/team/web ^1.0.0: 1.0.0 → 1.1.0\n",
		"  "+f.host+"/team/new latest → 2.0.0 (new)\n")
}

// TestFetchRefusesAManifestForAnotherPack: through the real command, a
// registry answering team/a with team/b's manifest is an error, and no
// mockly.lock is written for it.
func TestFetchRefusesAManifestForAnotherPack(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/a:1.0.0\n")
	f.publish("team/b:1.0.0", "/b")
	from := filepath.Join(f.layout.Root, "v1", "packs", "team", "b", "1.0.0")
	to := filepath.Join(f.layout.Root, "v1", "packs", "team", "a", "1.0.0")
	entries, err := os.ReadDir(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(to, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		writeTestFile(t, filepath.Join(to, e.Name()), readFile(t, filepath.Join(from, e.Name())))
	}

	err = f.run(fetchCmd)
	if err == nil || !strings.Contains(err.Error(), "served a manifest for team/b:1.0.0 when asked for team/a:1.0.0") {
		t.Fatalf("err = %v, want the identity mismatch", err)
	}
	if _, err := os.Stat(f.lockPath); !os.IsNotExist(err) {
		t.Fatalf("mockly.lock was written for a refused pack (stat err = %v)", err)
	}
	if n := cachedPacks(t); n != 0 {
		t.Fatalf("cache holds %d packs after a refused manifest", n)
	}
}
