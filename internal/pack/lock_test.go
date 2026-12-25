package pack_test

import (
	"errors"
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
	l.Upsert(pack.LockEntry{Ref: "h.io/b/pkg", Tag: "^1.0.0", ResolvedTag: "1.2.3", Integrity: fakeDigest("bbb"), ManifestIntegrity: fakeDigest("mmm")})
	l.Upsert(pack.LockEntry{Ref: "h.io/a/pkg", Tag: "2.0.0", ResolvedTag: "2.0.0", Integrity: fakeDigest("aaa"), ManifestIntegrity: fakeDigest("nnn")})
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
		{Ref: "h.io/a/b", Tag: "1.0.0", ResolvedTag: "1.0.0", Integrity: fakeDigest("x"), ManifestIntegrity: fakeDigest("y")},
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
	if len(got.Packs) != 1 || got.Packs[0].Integrity != fakeDigest("x") {
		t.Errorf("round-trip mismatch: %+v", got.Packs)
	}
}

// TestLockSaveIsAtomic: Save replaces the file through a temp file + rename,
// leaving nothing else behind, keeping the file's mode, and writing through a
// symlink rather than replacing it.
func TestLockSaveIsAtomic(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.lock")
	if err := os.WriteFile(target, []byte("version: 1\npacks: []\nend: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, pack.LockFileName)
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("SKIPPED: this test needs symbolic links, which can't be created here (%v); Save writing through a link is not covered on this platform", err)
	}

	lf := &pack.LockFile{}
	lf.Upsert(pack.LockEntry{Ref: "a.io/ns/name", Tag: "1.0.0", ResolvedTag: "1.0.0", Integrity: fakeDigest("aa"), ManifestIntegrity: fakeDigest("bb")})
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
	if fi, _ := os.Stat(target); posixPerms && fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %o, want the original 600", fi.Mode().Perm())
	}
	got, err := pack.LoadLock(target)
	if err != nil || got.Find("a.io/ns/name") == nil {
		t.Fatalf("LoadLock = %+v, %v", got, err)
	}
}

// fakeDigest returns a well-formed integrity string that is different for
// every seed.
func fakeDigest(seed string) string { return pack.DigestBytes([]byte(seed)) }

// threeEntryLock is a saved lock pinning three packs, and its text.
func threeEntryLock(t *testing.T) (path, text string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), pack.LockFileName)
	l := &pack.LockFile{}
	l.Upsert(pack.LockEntry{Ref: "reg.example/team/api", Tag: "^1.0.0", ResolvedTag: "1.2.0", Integrity: fakeDigest("a"), ManifestIntegrity: fakeDigest("am")})
	l.Upsert(pack.LockEntry{Ref: "reg.example/team/web", Tag: "", ResolvedTag: "3.0.0-rc.1", Integrity: fakeDigest("w"), ManifestIntegrity: ""})
	l.Upsert(pack.LockEntry{Ref: "localhost:5000/other/db", Tag: "2.0.0", ResolvedTag: "2.0.0", Integrity: fakeDigest("d"), ManifestIntegrity: fakeDigest("dm")})
	if err := l.Save(path); err != nil {
		t.Fatal(err)
	}
	return path, mustRead(t, path)
}

// TestLockFileFormat pins the bytes of a written lock: it is committed to
// version control, so its shape is an interface.
func TestLockFileFormat(t *testing.T) {
	_, text := threeEntryLock(t)
	want := "version: 1\n" +
		"packs:\n" +
		"    - ref: localhost:5000/other/db\n" +
		"      tag: 2.0.0\n" +
		"      resolved_tag: 2.0.0\n" +
		"      integrity: " + fakeDigest("d") + "\n" +
		"      manifest_integrity: " + fakeDigest("dm") + "\n" +
		"    - ref: reg.example/team/api\n" +
		"      tag: ^1.0.0\n" +
		"      resolved_tag: 1.2.0\n" +
		"      integrity: " + fakeDigest("a") + "\n" +
		"      manifest_integrity: " + fakeDigest("am") + "\n" +
		"    - ref: reg.example/team/web\n" +
		"      tag: \"\"\n" +
		"      resolved_tag: 3.0.0-rc.1\n" +
		"      integrity: " + fakeDigest("w") + "\n" +
		"      manifest_integrity: \"\"\n" +
		"# End of mockly.lock. mockly refuses a lock without this line (a truncated one).\n" +
		"end: true\n"
	if text != want {
		t.Fatalf("a saved lock is\n%s\nwant\n%s", text, want)
	}

	// An empty lock is a lock too.
	path := filepath.Join(t.TempDir(), pack.LockFileName)
	if err := (&pack.LockFile{}).Save(path); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, path); got != "version: 1\npacks: []\n# End of mockly.lock. mockly refuses a lock without this line (a truncated one).\nend: true\n" {
		t.Fatalf("an empty lock is %q", got)
	}
	if l, err := pack.LoadLock(path); err != nil || l == nil || len(l.Packs) != 0 {
		t.Fatalf("LoadLock = %+v, %v", l, err)
	}
}

// TestLoadLockDetectsEveryTruncation is the regression test for a damaged
// lock silently re-pinning: cutting a real three-entry lock at each of its
// offsets gave 13 files that loaded as a lock of no packs and 176 that
// loaded with fewer packs than were pinned — and the next run resolved the
// missing ones afresh. No proper prefix of a lock is a lock.
func TestLoadLockDetectsEveryTruncation(t *testing.T) {
	path, text := threeEntryLock(t)
	for cut := 0; cut < len(text); cut++ {
		writeFile(t, path, text[:cut])
		lock, err := pack.LoadLock(path)
		if cut == len(text)-1 {
			// Only the final newline is missing: everything is there.
			if err != nil || len(lock.Packs) != 3 {
				t.Fatalf("without its final newline: %+v, %v", lock, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("the first %d of %d bytes load as a lock of %d pack(s):\n%s", cut, len(text), len(lock.Packs), text[:cut])
		}
		if !errors.Is(err, pack.ErrLockDamaged) {
			t.Fatalf("cut at %d: err = %v, want ErrLockDamaged", cut, err)
		}
		if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "restore it from version control, or delete it and run `mockly fetch`") {
			t.Fatalf("cut at %d: err = %v, want it to name the file and say how to recover", cut, err)
		}
		if errors.Is(err, pack.ErrLockEmpty) != (strings.TrimSpace(text[:cut]) == "") {
			t.Fatalf("cut at %d: errors.Is(err, ErrLockEmpty) = %v for %q", cut, errors.Is(err, pack.ErrLockEmpty), text[:cut])
		}
	}
	writeFile(t, path, text)
	if lock, err := pack.LoadLock(path); err != nil || len(lock.Packs) != 3 {
		t.Fatalf("the whole lock: %+v, %v", lock, err)
	}
}

// TestLoadLockIsStrict: a lock is read as exactly what Save writes. Anything
// else used to load as "empty" (and be overwritten) or as a lock with the
// offending part ignored.
func TestLoadLockIsStrict(t *testing.T) {
	_, text := threeEntryLock(t)
	entry := "    - ref: reg.example/team/api\n      tag: ^1.0.0\n      resolved_tag: 1.2.0\n      integrity: " + fakeDigest("a") + "\n      manifest_integrity: " + fakeDigest("am") + "\n"
	if !strings.Contains(text, entry) {
		t.Fatalf("the fixture has changed shape:\n%s", text)
	}
	edit := func(old, replacement string) string {
		if !strings.Contains(text, old) {
			t.Fatalf("the fixture does not contain %q", old)
		}
		return strings.Replace(text, old, replacement, 1)
	}
	lock := func(body string) string { return "version: 1\npacks:\n" + body + "end: true\n" }
	for name, tc := range map[string]struct{ content, want string }{
		"zero bytes":                 {"", "is empty"},
		"white space":                {" \n\t\n", "is empty"},
		"only comments":              {"# managed by mockly\n\n# nothing yet\n", "is empty"},
		"yaml null":                  {"---\n", "is not a mapping"},
		"null":                       {"null\n", "is not a mapping"},
		"empty mapping":              {"{}\n", "has no version"},
		"a list":                     {"- a\n", "is not a mapping"},
		"a scalar":                   {"version\n", "is not a mapping"},
		"not yaml":                   {"{{{{", "is not valid YAML"},
		"unknown key":                {"foo: bar\n", `unknown key "foo"`},
		"unknown key in a full lock": {edit("version: 1\n", "version: 1\nfoo: bar\n"), `unknown key "foo" (line 2)`},
		"misspelt version":           {edit("version: 1\n", "versoin: 1\n"), `unknown key "versoin"`},
		"misspelt packs":             {edit("packs:\n", "pack:\n"), `unknown key "pack"`},
		"no version":                 {edit("version: 1\n", ""), "has no version"},
		"version 0":                  {edit("version: 1\n", "version: 0\n"), "unsupported version 0"},
		"version not a number":       {edit("version: 1\n", "version: one\n"), "is not a number"},
		"version a list":             {edit("version: 1\n", "version: [1]\n"), "is not a number"},
		"no packs":                   {"version: 1\nend: true\n", "has no packs list"},
		"packs not a list":           {"version: 1\npacks: {}\nend: true\n", "packs (line 2) is not a list"},
		"version twice":              {edit("version: 1\n", "version: 1\nversion: 1\n"), "repeats a key"},
		"packs twice":                {text + "packs: []\n", "repeats a key"},
		"no end marker":              {edit("end: true\n", ""), "does not end with the line `end: true`"},
		"end marker false":           {edit("end: true\n", "end: false\n"), "is not `end: true`"},
		"end marker a string":        {edit("end: true\n", "end: \"true\"\n"), "is not `end: true`"},
		"end marker first":           {"end: true\n" + edit("end: true\n", ""), "content after the end marker"},
		"end marker before packs":    {edit("packs:\n", "end: true\npacks:\n"), "content after the end marker"},
		"end marker twice":           {text + "end: true\n", "repeats a key"},
		"two documents":              {text + "---\nversion: 1\n", "more than one YAML document"},
		"entry not a mapping":        {lock("    - reg.example/team/api\n"), "is not a mapping"},
		"unknown entry key":          {lock(entry + "      checksum: x\n"), `unknown key "checksum"`},
		"misspelt entry key":         {lock(strings.Replace(entry, "resolved_tag", "resolved", 1)), `unknown key "resolved"`},
		"entry key twice":            {lock(entry + "      tag: ^1.0.0\n"), `has the key "tag" twice`},
		"entry value a list":         {lock(strings.Replace(entry, "tag: ^1.0.0", "tag: [1]", 1)), "has a tag that is not a plain value"},
		"entry without ref":          {lock(strings.Replace(entry, "    - ref: reg.example/team/api\n      tag:", "    - tag:", 1)), "has no ref"},
		"entry without tag":          {lock(strings.Replace(entry, "      tag: ^1.0.0\n", "", 1)), "has no tag"},
		"entry without resolved_tag": {lock(strings.Replace(entry, "      resolved_tag: 1.2.0\n", "", 1)), "has no resolved_tag"},
		"entry without integrity":    {lock(strings.Replace(entry, "      integrity: "+fakeDigest("a")+"\n", "", 1)), "has no integrity"},
		"two entries for one pack":   {lock(entry + entry), "two entries for reg.example/team/api"},
		"bad ref":                    {lock(strings.Replace(entry, "reg.example/team/api", "team/api", 1)), "is not host/namespace/name"},
		"ref with a tag":             {lock(strings.Replace(entry, "reg.example/team/api", "reg.example/team/api:1.0.0", 1)), "is not host/namespace/name"},
		"ref with upper case":        {lock(strings.Replace(entry, "reg.example/team/api", "reg.example/Team/api", 1)), "is not host/namespace/name"},
		"bad tag":                    {lock(strings.Replace(entry, "tag: ^1.0.0", "tag: newest", 1)), `has the tag "newest"`},
		"bad resolved_tag":           {lock(strings.Replace(entry, "resolved_tag: 1.2.0", "resolved_tag: ^1.2.0", 1)), `has the resolved_tag "^1.2.0"`},
		"resolved_tag with build":    {lock(strings.Replace(entry, "resolved_tag: 1.2.0", "resolved_tag: 1.2.0+b", 1)), `has the resolved_tag "1.2.0+b"`},
		"leading-zero resolved_tag":  {lock(strings.Replace(entry, "resolved_tag: 1.2.0", "resolved_tag: 01.2.0", 1)), "leading zeros are not allowed in a version (01.2.0)"},
		"leading-zero tag":           {lock(strings.Replace(entry, "tag: ^1.0.0", "tag: ^01.0.0", 1)), "leading zeros are not allowed in a version (01.0.0)"},
		"empty resolved_tag":         {lock(strings.Replace(entry, "resolved_tag: 1.2.0", "resolved_tag: \"\"", 1)), `has the resolved_tag ""`},
		"short integrity":            {lock(strings.Replace(entry, fakeDigest("a"), fakeDigest("a")[:40], 1)), "which is not sha256-<64 hex digits>"},
		"integrity of another kind":  {lock(strings.Replace(entry, fakeDigest("a"), "sha512-"+fakeDigest("a")[7:], 1)), `has the integrity "sha512-`},
		"upper-case integrity":       {lock(strings.Replace(entry, fakeDigest("a"), strings.ToUpper(fakeDigest("a")), 1)), "has the integrity"},
		"bad manifest_integrity":     {lock(strings.Replace(entry, fakeDigest("am"), "sha256-zz", 1)), `has the manifest_integrity "sha256-zz"`},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), pack.LockFileName)
			writeFile(t, path, tc.content)
			lock, err := pack.LoadLock(path)
			if err == nil {
				t.Fatalf("loaded as %+v", lock)
			}
			if !errors.Is(err, pack.ErrLockDamaged) || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), path) {
				t.Fatalf("err = %v, want ErrLockDamaged naming the file and containing %q", err, tc.want)
			}
			if !strings.Contains(err.Error(), "restore it from version control, or delete it and run `mockly fetch`") {
				t.Fatalf("err = %v, want it to say how to recover", err)
			}
			if got, want := errors.Is(err, pack.ErrLockEmpty), tc.want == "is empty"; got != want {
				t.Fatalf("errors.Is(err, ErrLockEmpty) = %v, want %v", got, want)
			}
		})
	}

	// What a hand may legitimately do to it still loads: comments, a bare
	// "packs:", an entry without a manifest digest, another key order.
	for name, content := range map[string]string{
		"comments":                "# a comment\n" + edit("packs:\n", "packs: # the pins\n"),
		"bare packs":              "version: 1\npacks:\nend: true\n",
		"no manifest_integrity":   lock(strings.Replace(entry, "      manifest_integrity: "+fakeDigest("am")+"\n", "", 1)),
		"null manifest_integrity": lock(strings.Replace(entry, "manifest_integrity: "+fakeDigest("am"), "manifest_integrity:", 1)),
		"keys in another order":   "packs:\n" + entry + "version: 1\nend: true\n",
		"an entry deleted":        edit(entry, ""),
		"trailing comment":        text + "# bye\n",
		"no final newline":        strings.TrimSuffix(text, "\n"),
		"flow style":              "{version: 1, packs: [], end: true}\n",
	} {
		path := filepath.Join(t.TempDir(), pack.LockFileName)
		writeFile(t, path, content)
		if _, err := pack.LoadLock(path); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A lock from a newer mockly asks for an upgrade, not for being deleted.
	path := filepath.Join(t.TempDir(), pack.LockFileName)
	writeFile(t, path, edit("version: 1\n", "version: 2\n"))
	_, err := pack.LoadLock(path)
	if !errors.Is(err, pack.ErrLockDamaged) || !strings.Contains(err.Error(), "was written by a newer mockly") || !strings.Contains(err.Error(), "upgrade mockly") || strings.Contains(err.Error(), "delete it") {
		t.Fatalf("version 2: err = %v", err)
	}
}

// TestLockSaveRefusesWhatWouldNotLoad: mockly never writes a lock it would
// then refuse to read, and never replaces a good one with such a thing.
func TestLockSaveRefusesWhatWouldNotLoad(t *testing.T) {
	path, text := threeEntryLock(t)
	for name, e := range map[string]pack.LockEntry{
		"bad integrity":    {Ref: "reg.example/team/x", Tag: "1.0.0", ResolvedTag: "1.0.0", Integrity: "sha256-aa"},
		"no resolved tag":  {Ref: "reg.example/team/x", Tag: "1.0.0", Integrity: fakeDigest("x")},
		"bad ref":          {Ref: "x", Tag: "1.0.0", ResolvedTag: "1.0.0", Integrity: fakeDigest("x")},
		"newline in a ref": {Ref: "reg.example/team/x\nend: true", Tag: "1.0.0", ResolvedTag: "1.0.0", Integrity: fakeDigest("x")},
	} {
		l, err := pack.LoadLock(path)
		if err != nil {
			t.Fatal(err)
		}
		l.Upsert(e)
		if err := l.Save(path); err == nil || !strings.Contains(err.Error(), "not writing") {
			t.Errorf("%s: Save = %v, want a refusal", name, err)
		}
		if mustRead(t, path) != text {
			t.Fatalf("%s: the lock on disk was changed", name)
		}
	}
}
