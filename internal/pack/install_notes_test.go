package pack_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestInstallNotesEveryChangeToAnExistingLock is the regression test for
// silent re-pinning: whenever a run that may write the lock pins a pack an
// existing lock had no entry for, or moves a pack to another version, it
// says so, pack by pack — whatever the reason the entry was missing.
func TestInstallNotesEveryChangeToAnExistingLock(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "api v1.0", 8080)
	reg.publish("team/web:1.0.0", "web v1.0", 8081)
	api, web := reg.host+"/team/api", reg.host+"/team/web"
	both := specs(reg.ref("team/api:^1.0.0"), reg.ref("team/web:^1.0.0"))
	install := func(sp []pack.Spec, lock *pack.LockFile, opts pack.InstallOptions) (*pack.LockFile, string) {
		t.Helper()
		var log logged
		_, out, err := log.installer(t).Install(context.Background(), sp, lock, opts)
		if err != nil {
			t.Fatal(err)
		}
		return out, log.String()
	}
	clone := func(l *pack.LockFile) *pack.LockFile {
		return &pack.LockFile{Version: l.Version, Packs: append([]pack.LockEntry(nil), l.Packs...)}
	}

	// A lock being created: nothing to compare with, nothing to note.
	full, notes := install(both, nil, pack.InstallOptions{})
	if notes != "" {
		t.Fatalf("creating a lock: notes = %q, want none", notes)
	}
	// Nothing changes: nothing to note.
	if _, notes := install(both, clone(full), pack.InstallOptions{}); notes != "" {
		t.Fatalf("an up-to-date lock: notes = %q, want none", notes)
	}

	reg.publish("team/api:1.9.0", "api v1.9", 8080)

	// The lock has lost its entry for api (a bad merge, a hand edit, a
	// damaged file that still parsed): api is resolved afresh — to the
	// newest version — and that must not pass unnoticed.
	onlyWeb := &pack.LockFile{Version: pack.LockVersion, Packs: []pack.LockEntry{*full.Find(web)}}
	lock, notes := install(both, onlyWeb, pack.InstallOptions{})
	if want := "mockly.lock: pinned " + api + " at 1.9.0"; notes != want {
		t.Fatalf("a pack without an entry in an existing lock: notes = %q, want %q", notes, want)
	}
	if lock.Find(api).ResolvedTag != "1.9.0" {
		t.Fatalf("lock = %+v", lock)
	}

	// mockly update moves api.
	lock, notes = install(both, clone(full), pack.InstallOptions{Mode: pack.ModeUpdate})
	if want := "mockly.lock: " + api + ": 1.0.0 \u2192 1.9.0"; notes != want {
		t.Fatalf("update: notes = %q, want %q", notes, want)
	}
	if lock.Find(api).ResolvedTag != "1.9.0" || lock.Find(web).ResolvedTag != "1.0.0" {
		t.Fatalf("lock = %+v", lock)
	}

	// An edited tag in mockly.yaml moves it too.
	edited := specs(reg.ref("team/api:1.9.0"), reg.ref("team/web:^1.0.0"))
	if _, notes := install(edited, clone(full), pack.InstallOptions{}); notes != "mockly.lock: "+api+": 1.0.0 \u2192 1.9.0" {
		t.Fatalf("edited tag: notes = %q", notes)
	}

	// Several changes: one line each.
	reg.publish("team/web:1.5.0", "web v1.5", 8081)
	_, notes = install(both, clone(full), pack.InstallOptions{Mode: pack.ModeUpdate})
	for _, want := range []string{"mockly.lock: " + api + ": 1.0.0 \u2192 1.9.0", "mockly.lock: " + web + ": 1.0.0 \u2192 1.5.0"} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes = %q, want a line %q", notes, want)
		}
	}
	if strings.Count(notes, "\n") != 1 {
		t.Errorf("notes = %q, want exactly two lines", notes)
	}

	// What does not touch the lock has nothing to say about it: an ad-hoc
	// fetch of a declared pack, and anything frozen.
	adhoc := specs(reg.ref("team/api:1.9.0"))
	lock, notes = install(adhoc, clone(full), pack.InstallOptions{SkipConflictCheck: true, NoLockUpdate: map[string]bool{api: true}})
	if notes != "" || lock.Find(api).ResolvedTag != "1.0.0" {
		t.Fatalf("NoLockUpdate: notes = %q, lock = %+v", notes, lock.Find(api))
	}
	if _, notes := install(both, clone(full), pack.InstallOptions{Mode: pack.ModeFrozen}); notes != "" {
		t.Fatalf("frozen: notes = %q", notes)
	}
}
