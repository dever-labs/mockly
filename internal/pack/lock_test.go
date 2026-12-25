package pack_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

func TestLockRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), pack.LockFileName)

	// Missing file -> (nil, nil).
	lf, err := pack.LoadLock(path)
	if err != nil || lf != nil {
		t.Fatalf("LoadLock(missing) = (%v, %v), want (nil, nil)", lf, err)
	}

	l := &pack.LockFile{}
	l.Upsert(pack.LockEntry{Ref: "h.io/b/pkg", Tag: "^1.0.0", ResolvedTag: "1.2.3", Integrity: "sha256-bbb", ManifestIntegrity: "sha256-mmm"})
	l.Upsert(pack.LockEntry{Ref: "h.io/a/pkg", Tag: "2.0.0", ResolvedTag: "2.0.0", Integrity: "sha256-aaa", ManifestIntegrity: "sha256-nnn"})
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}

	got, err := pack.LoadLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != pack.LockVersion {
		t.Errorf("version = %d, want %d", got.Version, pack.LockVersion)
	}
	// Upsert keeps packs sorted by ref.
	if len(got.Packs) != 2 || got.Packs[0].Ref != "h.io/a/pkg" || got.Packs[1].Ref != "h.io/b/pkg" {
		t.Fatalf("packs not sorted/round-tripped: %+v", got.Packs)
	}
	if e := got.Find("h.io/b/pkg"); e == nil || e.ResolvedTag != "1.2.3" {
		t.Errorf("Find(b) = %+v", e)
	}
	if e := got.Find("h.io/missing/x"); e != nil {
		t.Errorf("Find(missing) = %+v, want nil", e)
	}
}

func TestLockUpsertReplaces(t *testing.T) {
	l := &pack.LockFile{}
	l.Upsert(pack.LockEntry{Ref: "h.io/a/pkg", Tag: "^1.0.0", ResolvedTag: "1.0.0"})
	l.Upsert(pack.LockEntry{Ref: "h.io/a/pkg", Tag: "^1.0.0", ResolvedTag: "1.5.0"})
	if len(l.Packs) != 1 || l.Packs[0].ResolvedTag != "1.5.0" {
		t.Errorf("upsert should replace in place: %+v", l.Packs)
	}
}

func TestLockCheckDrift(t *testing.T) {
	ref := func(s string) pack.Reference {
		r, err := pack.ParseReference(s)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	l := &pack.LockFile{Version: pack.LockVersion, Packs: []pack.LockEntry{
		{Ref: "mockly-packs.dever.dk/team/api", Tag: "^2.3.0", ResolvedTag: "2.4.1"},
	}}

	// In sync.
	if err := l.CheckDrift([]pack.Reference{ref("team/api:^2.3.0")}); err != nil {
		t.Errorf("CheckDrift(in-sync) = %v, want nil", err)
	}
	// Declared pack missing from lock.
	if err := l.CheckDrift([]pack.Reference{ref("team/other:1.0.0")}); err == nil {
		t.Error("CheckDrift should fail when a declared pack is absent from the lock")
	}
	// Tag drift between mockly.yaml and the lock.
	if err := l.CheckDrift([]pack.Reference{ref("team/api:^2.4.0")}); err == nil {
		t.Error("CheckDrift should fail when the declared tag differs from the lock")
	}
	// nil lock always drifts.
	var nilLock *pack.LockFile
	if err := nilLock.CheckDrift([]pack.Reference{ref("team/api:^2.3.0")}); err == nil {
		t.Error("CheckDrift on nil lock should fail")
	}
}

func TestIntegrity(t *testing.T) {
	data := []byte("hello pack")
	integ := pack.DigestBytes(data)
	if err := pack.VerifyIntegrity(data, integ); err != nil {
		t.Errorf("VerifyIntegrity(matching) = %v", err)
	}
	if err := pack.VerifyIntegrity([]byte("tampered"), integ); err == nil {
		t.Error("VerifyIntegrity should fail on mismatched data")
	}
	if err := pack.VerifyIntegrity(data, "md5-abc"); err == nil {
		t.Error("VerifyIntegrity should reject unsupported algorithms")
	}
}

// A lock written by Save must re-load identically through a real file.
func TestLockSaveLoadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), pack.LockFileName)
	l := &pack.LockFile{Version: pack.LockVersion, Packs: []pack.LockEntry{
		{Ref: "h.io/a/b", Tag: "1.0.0", ResolvedTag: "1.0.0", Integrity: "sha256-x", ManifestIntegrity: "sha256-y"},
	}}
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock not written: %v", err)
	}
	got, err := pack.LoadLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Packs) != 1 || got.Packs[0].Integrity != "sha256-x" {
		t.Errorf("round-trip mismatch: %+v", got.Packs)
	}
}

// TestLockSaveIsAtomic: Save replaces the file through a temp file + rename,
// leaving nothing else behind, keeping the file's mode, and writing through a
// symlink rather than replacing it.
func TestLockSaveIsAtomic(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.lock")
	if err := os.WriteFile(target, []byte("version: 1\npacks: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, pack.LockFileName)
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	lf := &pack.LockFile{}
	lf.Upsert(pack.LockEntry{Ref: "a.io/ns/name", Tag: "1.0.0", ResolvedTag: "1.0.0", Integrity: "sha256-aa", ManifestIntegrity: "sha256-bb"})
	if err := lf.Save(link); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("directory holds %d entries after Save, want the lock and its symlink", len(entries))
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the symlink was replaced (mode %v, err %v)", fi.Mode(), err)
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want the original 600", fi.Mode().Perm())
	}
	got, err := pack.LoadLock(target)
	if err != nil || got.Find("a.io/ns/name") == nil {
		t.Fatalf("LoadLock = %+v, %v", got, err)
	}
}

// TestLoadLockEmptyFile is the regression test for a zero-byte mockly.lock
// (a `touch`, or a write that was cut short) failing every command with
// "unsupported version 0": a lock with nothing in it pins nothing, and is
// filled in by the next resolve — except under --frozen-lockfile, which says
// that it is empty.
func TestLoadLockEmptyFile(t *testing.T) {
	for name, content := range map[string]string{
		"zero bytes":    "",
		"whitespace":    " \n\t\n",
		"only comments": "# managed by mockly\n\n# nothing yet\n",
		"yaml null":     "---\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), pack.LockFileName)
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			lock, err := pack.LoadLock(path)
			if err != nil {
				t.Fatalf("LoadLock: %v", err)
			}
			if lock == nil || lock.Version != pack.LockVersion || len(lock.Packs) != 0 {
				t.Fatalf("LoadLock = %+v, want an empty lock of the current version", lock)
			}
			if err := lock.CheckDrift(nil); err != nil {
				t.Fatalf("nothing declared: %v", err)
			}
			ref, _ := pack.ParseReference("h.io/ns/name:^1.0.0")
			err = lock.CheckDrift([]pack.Reference{ref})
			if err == nil || !strings.Contains(err.Error(), "mockly.lock is empty") {
				t.Fatalf("frozen check on an empty lock: err = %v, want it to say the lock is empty", err)
			}
			// It can be filled in and saved like any other.
			lock.Upsert(pack.LockEntry{Ref: "h.io/ns/name", Tag: "^1.0.0", ResolvedTag: "1.2.0", Integrity: "sha256-aa", ManifestIntegrity: "sha256-bb"})
			if err := lock.Save(path); err != nil {
				t.Fatal(err)
			}
			if again, err := pack.LoadLock(path); err != nil || again.Find("h.io/ns/name") == nil {
				t.Fatalf("after Save: %+v, %v", again, err)
			}
		})
	}

	// A file that has content but no usable version is still an error.
	for name, content := range map[string]string{
		"packs without a version": "packs:\n  - ref: h.io/ns/name\n    tag: 1.0.0\n",
		"future version":          "version: 2\npacks: []\n",
		"not yaml":                "{{{{",
	} {
		path := filepath.Join(t.TempDir(), pack.LockFileName)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if lock, err := pack.LoadLock(path); err == nil {
			t.Errorf("%s: LoadLock = %+v, want an error", name, lock)
		}
	}
}
