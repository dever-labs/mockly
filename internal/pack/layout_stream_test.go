package pack_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// stage writes a tarball into a "_staging" directory under the layout root,
// the way a registry server stages an upload, and returns its path.
func stage(t *testing.T, l pack.Layout, tarball []byte) string {
	t.Helper()
	dir := filepath.Join(l.Root, "_staging")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.CreateTemp(dir, "upload-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(tarball); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return f.Name()
}

// treeListing lists every file and directory under root, relative to it.
func treeListing(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(path string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if rel, _ := filepath.Rel(root, path); rel != "." {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func hexDigest(tarball []byte) string {
	return strings.TrimPrefix(pack.DigestBytes(tarball), "sha256-")
}

func TestLayoutPublishFileMovesTheStagedTarballIntoPlace(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	tb := buildTarball(t, ref, "one")
	staged := stage(t, l, tb)

	m, err := l.PublishFile(ref, staged, hexDigest(tb), time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if m.Tarball == nil || m.Tarball.SHA256 != hexDigest(tb) || m.Tarball.SizeBytes != int64(len(tb)) {
		t.Fatalf("served manifest tarball = %+v", m.Tarball)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Errorf("the staged file was copied rather than moved (stat err = %v)", err)
	}
	verDir := filepath.Join(l.Root, "v1/packs/team/api/1.0.0")
	if got, _ := os.ReadFile(filepath.Join(verDir, "pack.tar.gz")); !bytes.Equal(got, tb) {
		t.Fatal("stored tarball differs from the upload")
	}
	// The staged file was private; what is served must be readable.
	if fi, _ := os.Stat(filepath.Join(verDir, "pack.tar.gz")); posixPerms && fi.Mode().Perm() != 0o644 {
		t.Errorf("tarball mode = %o, want 644", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(verDir); posixPerms && fi.Mode().Perm() != 0o755 {
		t.Errorf("version dir mode = %o, want 755", fi.Mode().Perm())
	}
	if ix := readIndex(t, l, "team/api"); len(ix.Versions) != 1 || ix.Versions[0].SHA256 != hexDigest(tb) || ix.Latest != "1.0.0" {
		t.Fatalf("index = %+v", ix)
	}
	want := []string{"_staging", "v1", "v1/packs", "v1/packs/team", "v1/packs/team/api", "v1/packs/team/api/.publish.lock", "v1/packs/team/api/1.0.0",
		"v1/packs/team/api/1.0.0/info.json", "v1/packs/team/api/1.0.0/manifest.json", "v1/packs/team/api/1.0.0/pack.tar.gz",
		"v1/packs/team/api/index.json"}
	if got := treeListing(t, l.Root); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("storage holds\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Publishing the same bytes again is a no-op that leaves its staged
	// file for the caller to remove; different bytes are refused.
	again := stage(t, l, tb)
	if _, err := l.PublishFile(ref, again, "", time.Now()); err != nil {
		t.Fatalf("identical re-publish: %v", err)
	}
	if _, err := l.PublishFile(ref, stage(t, l, buildTarball(t, ref, "two")), "", time.Now()); !errors.Is(err, pack.ErrVersionExists) {
		t.Fatalf("different content: err = %v, want ErrVersionExists", err)
	}
}

func TestLayoutPublishFileChecksTheExpectedDigest(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	tb := buildTarball(t, ref, "one")
	staged := stage(t, l, tb)
	_, err := l.PublishFile(ref, staged, strings.Repeat("0", 64), time.Now())
	if err == nil || errors.Is(err, pack.ErrInvalidPack) || !strings.Contains(err.Error(), "not the tarball that was received") {
		t.Fatalf("err = %v, want a (non-ErrInvalidPack) digest mismatch", err)
	}
	if got := treeListing(t, l.Root); len(got) != 2 { // _staging and the staged file
		t.Fatalf("a refused publish wrote %v", got)
	}
	// A staged file that isn't there is the caller's problem, not an invalid pack.
	if _, err := l.PublishFile(ref, filepath.Join(l.Root, "_staging", "gone"), "", time.Now()); !os.IsNotExist(err) || errors.Is(err, pack.ErrInvalidPack) {
		t.Fatalf("missing staged file: err = %v", err)
	}
}

// TestLayoutPublishFileLeavesNothingBehindOnRejection: whatever is wrong with
// the archive — including a checksum mismatch that only shows at the end of
// the stream — nothing is written to the layout.
func TestLayoutPublishFileLeavesNothingBehindOnRejection(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	all := entriesWithChecksums([]tarEntry{
		{name: "mockly.yaml", body: "protocols: {}\n"},
		{name: "late.txt", body: "late"},
	})
	// CHECKSUMS.sha256 first, and the file it doesn't match last.
	lateMismatch := []tarEntry{all[2], all[0], all[1], all[3], {name: "late.txt", body: "LATE"}}
	for name, tb := range map[string][]byte{
		"checksum mismatch at end of stream": craftTarball(t, lateMismatch),
		"not a pack":                         []byte("not gzip at all"),
		"trailing garbage":                   append(craftTarball(t, validEntries()), "garbage"...),
		"built as another ref":               buildTarball(t, mustRef(t, "reg.example/team/other:1.0.0"), "x"),
	} {
		t.Run(name, func(t *testing.T) {
			l := pack.Layout{Root: t.TempDir()}
			staged := stage(t, l, tb)
			if _, err := l.PublishFile(ref, staged, "", time.Now()); !errors.Is(err, pack.ErrInvalidPack) {
				t.Fatalf("err = %v, want ErrInvalidPack", err)
			}
			got := treeListing(t, l.Root)
			if len(got) != 2 || got[0] != "_staging" || !strings.HasPrefix(got[1], "_staging/upload-") {
				t.Fatalf("a rejected publish left %v; want only the caller's staged file", got)
			}
		})
	}
}

// TestLayoutPublishFileAcrossFilesystems: a tarball that can't be renamed
// into the layout (another filesystem) is copied — still as a stream — and
// the source left for the caller.
func TestLayoutPublishFileAcrossFilesystems(t *testing.T) {
	other, err := os.MkdirTemp("/dev/shm", "mockly-test-")
	if err != nil {
		t.Skipf("SKIPPED: this test needs a second filesystem to stage on and /dev/shm is not usable here (%v); the failing rename is injected instead by TestLayoutPublishFileCopiesWhenItCannotRename", err)
	}
	defer os.RemoveAll(other) //nolint:errcheck
	l := pack.Layout{Root: t.TempDir()}
	probe := filepath.Join(other, "probe")
	writeFile(t, probe, "x")
	if err := os.Rename(probe, filepath.Join(l.Root, "probe")); err == nil {
		os.Remove(filepath.Join(l.Root, "probe")) //nolint:errcheck
		t.Skip("SKIPPED: this test needs a second filesystem to stage on, and /dev/shm and the temp dir are one filesystem here; the failing rename is injected instead by TestLayoutPublishFileCopiesWhenItCannotRename")
	}

	ref := mustRef(t, "reg.example/team/api:1.0.0")
	tb := buildTarball(t, ref, "one")
	src := filepath.Join(other, "pack.tar.gz")
	if err := os.WriteFile(src, tb, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.PublishFile(ref, src, hexDigest(tb), time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(l.Root, "v1/packs/team/api/1.0.0/pack.tar.gz")); !bytes.Equal(got, tb) {
		t.Fatal("stored tarball differs from the source")
	}
}

// upstreamVersion publishes ref on a throwaway layout and returns exactly
// what a mirror would fetch for it: the served manifest.json and info.json,
// and the tarball.
func upstreamVersion(t *testing.T, ref pack.Reference, body string) (manifestRaw, infoRaw, tarball []byte) {
	t.Helper()
	up := pack.Layout{Root: t.TempDir()}
	tarball = buildTarball(t, ref, body)
	if _, err := up.Publish(ref, tarball, time.Now()); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(up.Root, "v1/packs", ref.Namespace, ref.Name, ref.Tag)
	return []byte(mustRead(t, filepath.Join(dir, "manifest.json"))), []byte(mustRead(t, filepath.Join(dir, "info.json"))), tarball
}

func TestLayoutImportFile(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	manifestRaw, infoRaw, tb := upstreamVersion(t, ref, "one")
	// Re-indented: the same manifest, other bytes — what a lock pins.
	manifestOther := bytes.ReplaceAll(manifestRaw, []byte("\n  "), []byte("\n    "))
	when := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

	l := pack.Layout{Root: t.TempDir()}
	staged := stage(t, l, tb)
	if err := l.ImportFile(ref, manifestOther, infoRaw, staged, when); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Errorf("the staged file was copied rather than moved (stat err = %v)", err)
	}
	verDir := filepath.Join(l.Root, "v1/packs/team/api/1.0.0")
	if got := mustRead(t, filepath.Join(verDir, "manifest.json")); got != string(manifestOther) {
		t.Fatal("served manifest.json is not byte-for-byte what was imported")
	}
	if got := mustRead(t, filepath.Join(verDir, "info.json")); got != string(infoRaw) {
		t.Fatal("served info.json is not byte-for-byte what was imported")
	}
	if got, _ := os.ReadFile(filepath.Join(verDir, "pack.tar.gz")); !bytes.Equal(got, tb) {
		t.Fatal("stored tarball differs")
	}
	ix := readIndex(t, l, "team/api")
	if len(ix.Versions) != 1 || !ix.Versions[0].PublishedAt.Equal(when) || ix.Versions[0].SHA256 != hexDigest(tb) {
		t.Fatalf("index = %+v", ix)
	}

	// Importing the same thing again is a no-op; other metadata bytes or
	// another tarball for the stored tag are conflicts.
	if err := l.ImportFile(ref, manifestOther, infoRaw, stage(t, l, tb), when); err != nil {
		t.Fatalf("identical re-import: %v", err)
	}
	if err := l.ImportFile(ref, manifestRaw, infoRaw, stage(t, l, tb), when); !errors.Is(err, pack.ErrVersionExists) {
		t.Fatalf("other manifest bytes: err = %v, want ErrVersionExists", err)
	}
	m2, i2, tb2 := upstreamVersion(t, ref, "two")
	if err := l.ImportFile(ref, m2, i2, stage(t, l, tb2), when); !errors.Is(err, pack.ErrVersionExists) {
		t.Fatalf("other tarball: err = %v, want ErrVersionExists", err)
	}
	if got := mustRead(t, filepath.Join(verDir, "manifest.json")); got != string(manifestOther) {
		t.Fatal("a refused import changed the stored manifest")
	}
}

func TestLayoutImportFileVerifiesBeforeWriting(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	manifestRaw, infoRaw, tb := upstreamVersion(t, ref, "one")
	_, _, otherTarball := upstreamVersion(t, ref, "two")
	otherManifest, otherInfo, _ := upstreamVersion(t, mustRef(t, "reg.example/team/other:1.0.0"), "one")
	footprintLie := bytes.Replace(manifestRaw, []byte("8080"), []byte("8181"), 1)
	sizeLie := bytes.Replace(manifestRaw, []byte(fmt.Sprintf(`"size_bytes": %d`, len(tb))), []byte(`"size_bytes": 1`), 1)
	if bytes.Equal(footprintLie, manifestRaw) || bytes.Equal(sizeLie, manifestRaw) {
		t.Fatal("test fixture: the manifest edits did not apply")
	}

	for name, tc := range map[string]struct {
		manifest, info, tarball []byte
		want                    string
	}{
		"tarball is not the manifest's":        {manifestRaw, infoRaw, otherTarball, "integrity mismatch"},
		"manifest names another pack":          {otherManifest, infoRaw, tb, "manifest names team/other"},
		"info names another pack":              {manifestRaw, otherInfo, tb, "info.json names team/other"},
		"served footprint differs from pack":   {footprintLie, infoRaw, tb, "does not match the manifest inside"},
		"served size differs from the tarball": {sizeLie, infoRaw, tb, "states a 1-byte tarball"},
		"manifest without a digest":            {[]byte(okManifestJSON), infoRaw, tb, "no tarball digest"},
		"tarball is not a pack":                {manifestRaw, infoRaw, []byte("junk"), "not gzip"},
	} {
		t.Run(name, func(t *testing.T) {
			l := pack.Layout{Root: t.TempDir()}
			staged := stage(t, l, tc.tarball)
			err := l.ImportFile(ref, tc.manifest, tc.info, staged, time.Now())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if got := treeListing(t, l.Root); len(got) != 2 {
				t.Fatalf("a refused import left %v", got)
			}
		})
	}
}

// publishVersions publishes the given tags of team/api, a second apart from
// base, and returns each tag's tarball digest.
func publishVersions(t *testing.T, l pack.Layout, base time.Time, tags ...string) map[string]string {
	t.Helper()
	digests := map[string]string{}
	for i, tag := range tags {
		ref := mustRef(t, "reg.example/team/api:"+tag)
		tb := buildTarball(t, ref, tag)
		if _, err := l.Publish(ref, tb, base.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
		digests[tag] = hexDigest(tb)
	}
	return digests
}

// TestLayoutSurvivesACorruptIndex is the regression test for a corrupt,
// truncated or zero-byte index.json making every publish to the pack fail
// forever while reads kept serving the corrupt bytes.
func TestLayoutSurvivesACorruptIndex(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, corrupt := range map[string]func(valid []byte) []byte{
		"zero bytes":         func([]byte) []byte { return nil },
		"whitespace":         func([]byte) []byte { return []byte("\n\n") },
		"truncated":          func(valid []byte) []byte { return valid[:len(valid)/2] },
		"garbage":            func([]byte) []byte { return []byte("\x00\x01 not json") },
		"schema_version 0":   func([]byte) []byte { return []byte(`{"name":"team/api","versions":[]}`) },
		"another pack's":     func(valid []byte) []byte { return bytes.Replace(valid, []byte("team/api"), []byte("team/zzz"), 1) },
		"missing altogether": nil,
	} {
		t.Run(name, func(t *testing.T) {
			l := pack.Layout{Root: t.TempDir()}
			digests := publishVersions(t, l, base, "1.0.0", "1.1.0")
			indexPath := filepath.Join(l.Root, "v1/packs/team/api/index.json")
			if corrupt == nil {
				if err := os.Remove(indexPath); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(indexPath, corrupt([]byte(mustRead(t, indexPath))), 0o644); err != nil {
				t.Fatal(err)
			}

			// A new version publishes, and the index lists all three.
			ref := mustRef(t, "reg.example/team/api:2.0.0")
			tb := buildTarball(t, ref, "2.0.0")
			if _, err := l.PublishFile(ref, stage(t, l, tb), "", base.Add(time.Hour)); err != nil {
				t.Fatalf("publish over a corrupt index: %v", err)
			}
			ix := readIndex(t, l, "team/api")
			if ix.Name != "team/api" || ix.Latest != "2.0.0" || len(ix.Versions) != 3 {
				t.Fatalf("index = %+v, want 1.0.0, 1.1.0 and 2.0.0 with latest 2.0.0", ix)
			}
			for tag, digest := range digests {
				if v := ix.Find(tag); v == nil || v.SHA256 != digest {
					t.Errorf("recovered entry for %s = %+v, want sha256 %s", tag, v, digest)
				}
			}
			if v := ix.Find("2.0.0"); v == nil || v.SHA256 != hexDigest(tb) {
				t.Errorf("new entry = %+v", v)
			}
		})
	}
}

// TestLayoutReconcile covers the function a server calls at startup: reads
// are repaired without waiting for a publish.
func TestLayoutReconcile(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := pack.Layout{Root: t.TempDir()}
	digests := publishVersions(t, l, base, "1.0.0", "1.1.0", "2.0.0-rc.1")
	packDir := filepath.Join(l.Root, "v1/packs/team/api")
	indexPath := filepath.Join(packDir, "index.json")

	// Consistent storage: nothing to say, nothing written.
	before, _ := os.Stat(indexPath)
	rep, err := l.Reconcile("team", "api")
	if err != nil || rep.Notable() {
		t.Fatalf("consistent pack: report = %+v, err = %v", rep, err)
	}
	if after, _ := os.Stat(indexPath); !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("Reconcile rewrote an index that was already right")
	}

	// A crash between the version-directory rename and the index write: the
	// index is the one from before 1.1.0 and 2.0.0-rc.1 were published.
	old := fmt.Sprintf(`{"schema_version":1,"name":"team/api","latest":"1.0.0","versions":[{"tag":"1.0.0","published_at":"2020-02-02T02:02:02Z","sha256":%q}]}`, digests["1.0.0"])
	if err := os.WriteFile(indexPath, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	// Plus leftovers that are not versions.
	writeFile(t, filepath.Join(packDir, "3.0.0", "manifest.json"), "{half written")
	writeFile(t, filepath.Join(packDir, ".9.9.9.tmp-123", "pack.tar.gz"), "partial")

	rep, err = l.Reconcile("team", "api")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rep.Added, ",") != "1.1.0,2.0.0-rc.1" || strings.Join(rep.Incomplete, ",") != "3.0.0" || len(rep.Missing) != 0 || !rep.Rewritten || rep.IndexProblem != "" {
		t.Fatalf("report = %+v", rep)
	}
	ix := readIndex(t, l, "team/api")
	if len(ix.Versions) != 3 || ix.Latest != "1.1.0" {
		t.Fatalf("index = %+v, want three versions with latest recomputed to the highest stable, 1.1.0", ix)
	}
	// The entry that was listed keeps its publish time; ordering is by time.
	if ix.Versions[0].Tag != "1.0.0" || ix.Versions[0].PublishedAt.Year() != 2020 {
		t.Fatalf("listed entry was not kept as it was: %+v", ix.Versions[0])
	}
	for _, v := range ix.Versions {
		if v.SHA256 != digests[v.Tag] {
			t.Errorf("%s: sha256 %s, want %s", v.Tag, v.SHA256, digests[v.Tag])
		}
	}

	// An index entry whose directory is gone is reported and stays listed.
	if err := os.RemoveAll(filepath.Join(packDir, "1.1.0")); err != nil {
		t.Fatal(err)
	}
	rep, err = l.Reconcile("team", "api")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rep.Missing, ",") != "1.1.0" || !strings.Contains(rep.String(), "listed but missing on disk: 1.1.0") {
		t.Fatalf("report = %+v (%s)", rep, rep)
	}
	if ix := readIndex(t, l, "team/api"); ix.Find("1.1.0") == nil || ix.Find("1.1.0").SHA256 != digests["1.1.0"] {
		t.Fatalf("the entry of a missing version was dropped: %+v", ix)
	}
	// It is the record that keeps the tag immutable: other bytes are still
	// refused, and the same bytes put the version back.
	ref := mustRef(t, "reg.example/team/api:1.1.0")
	if _, err := l.Publish(ref, buildTarball(t, ref, "other content"), time.Now()); err == nil || !strings.Contains(err.Error(), "inconsistent") {
		t.Fatalf("other bytes for a listed, missing version: err = %v", err)
	}
	if _, err := l.Publish(ref, buildTarball(t, ref, "1.1.0"), time.Now()); err != nil {
		t.Fatalf("restoring a listed, missing version with its own bytes: %v", err)
	}
	if rep, err := l.Reconcile("team", "api"); err != nil || len(rep.Missing) != 0 {
		t.Fatalf("after restoring: report = %+v, err = %v", rep, err)
	}

	// An index from a newer schema is not touched.
	future := `{"schema_version":2,"name":"team/api","versions":[]}`
	if err := os.WriteFile(indexPath, []byte(future), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reconcile("team", "api"); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("newer schema: err = %v", err)
	}
	if got := mustRead(t, indexPath); got != future {
		t.Fatal("an index of a newer schema was overwritten")
	}
	ref3 := mustRef(t, "reg.example/team/api:4.0.0")
	if _, err := l.Publish(ref3, buildTarball(t, ref3, "x"), time.Now()); err == nil || errors.Is(err, pack.ErrInvalidPack) {
		t.Fatalf("publish under a newer-schema index: err = %v, want a storage error", err)
	}
}

func TestLayoutReconcileAll(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	for _, name := range []string{"team/api", "team/web", "other/api"} {
		ref := mustRef(t, "reg.example/"+name+":1.0.0")
		if _, err := l.Publish(ref, buildTarball(t, ref, name), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// One pack with a zero-byte index, one with none, one fine; plus things
	// under v1/packs that are not packs.
	if err := os.WriteFile(filepath.Join(l.Root, "v1/packs/team/api/index.json"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(l.Root, "v1/packs/team/web/index.json")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(l.Root, "v1/packs/team/README"), "not a pack")
	writeFile(t, filepath.Join(l.Root, "v1/packs/.hidden/x/1.0.0/manifest.json"), "{}")

	reports, err := l.ReconcileAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 2 || reports[0].Pack != "team/api" || reports[0].IndexProblem != "empty" ||
		reports[1].Pack != "team/web" || reports[1].IndexProblem != "missing" {
		t.Fatalf("reports = %+v", reports)
	}
	for _, name := range []string{"team/api", "team/web", "other/api"} {
		if ix := readIndex(t, l, name); ix.Name != name || len(ix.Versions) != 1 || ix.Latest != "1.0.0" {
			t.Errorf("%s: index = %+v", name, ix)
		}
	}
	if reports, err := l.ReconcileAll(); err != nil || len(reports) != 0 {
		t.Fatalf("second run: reports = %+v, err = %v", reports, err)
	}
	// An empty or absent layout is fine.
	if reports, err := (pack.Layout{Root: filepath.Join(t.TempDir(), "nope")}).ReconcileAll(); err != nil || len(reports) != 0 {
		t.Fatalf("absent layout: %+v, %v", reports, err)
	}
}

// TestLayoutIndexSizeCapIsAnInvalidPack: a pack with so many versions that
// its index would outgrow what clients read is the publisher's problem (a
// 4xx), not a storage failure.
func TestLayoutIndexSizeCapIsAnInvalidPack(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	var b strings.Builder
	b.WriteString(`{"schema_version":1,"name":"team/api","latest":"0.0.1","versions":[`)
	for i := 1; i <= 40000; i++ {
		if i > 1 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"tag":"0.0.%d","published_at":"2026-01-01T00:00:00Z","sha256":%q}`, i, strings.Repeat("a", 64))
	}
	b.WriteString("]}")
	writeFile(t, filepath.Join(l.Root, "v1/packs/team/api/index.json"), b.String())

	ref := mustRef(t, "reg.example/team/api:1.0.0")
	_, err := l.Publish(ref, buildTarball(t, ref, "x"), time.Now())
	if !errors.Is(err, pack.ErrInvalidPack) || !strings.Contains(err.Error(), "index.json") || !strings.Contains(err.Error(), "too many versions") {
		t.Fatalf("err = %v, want ErrInvalidPack about index.json", err)
	}
	if _, err := os.Stat(filepath.Join(l.Root, "v1/packs/team/api/1.0.0")); !os.IsNotExist(err) {
		t.Fatal("a publish refused for its index size stored the version")
	}
}

// TestReferenceLengthCaps is the regression test for a 300-character name
// reaching the filesystem and coming back as ENAMETOOLONG (an HTTP 500 for
// an anonymous request on a registry).
func TestReferenceLengthCaps(t *testing.T) {
	seg := func(n int) string { return strings.Repeat("a", n) }
	okTag := "1.0.0-" + strings.Repeat("a", 122)   // 128
	longTag := "1.0.0-" + strings.Repeat("a", 123) // 129
	if len(okTag) != 128 || len(longTag) != 129 {
		t.Fatal("test fixture: tag lengths")
	}

	for _, s := range []string{
		"reg.example/" + seg(128) + "/" + seg(128) + ":" + okTag,
		"reg.example/team/api:^" + okTag[:127],
	} {
		if _, err := pack.ParseReference(s); err != nil {
			t.Errorf("at the limit: %v", err)
		}
	}
	for name, s := range map[string]string{
		"namespace": "reg.example/" + seg(129) + "/api:1.0.0",
		"name":      "reg.example/team/" + seg(300) + ":1.0.0",
		"tag":       "reg.example/team/api:" + longTag,
		"range tag": "reg.example/team/api:^" + okTag,
	} {
		_, err := pack.ParseReference(s)
		if err == nil || !strings.Contains(err.Error(), "over the limit of 128") {
			t.Errorf("%s: err = %v, want the length limit", name, err)
		}
		if err != nil && len(err.Error()) > 400 {
			t.Errorf("%s: the error quotes the whole over-long value (%d characters)", name, len(err.Error()))
		}
	}

	// A hand-built Reference (a registry server builds one from URL path
	// segments) gets no further.
	parent := t.TempDir()
	l := pack.Layout{Root: filepath.Join(parent, "root")}
	tb := buildTarball(t, mustRef(t, "reg.example/team/api:1.0.0"), "x")
	for name, ref := range map[string]pack.Reference{
		"namespace": {Namespace: seg(300), Name: "api", Tag: "1.0.0"},
		"name":      {Namespace: "team", Name: seg(129), Tag: "1.0.0"},
		"tag":       {Namespace: "team", Name: "api", Tag: longTag},
	} {
		if _, err := l.Publish(ref, tb, time.Now()); !errors.Is(err, pack.ErrInvalidPack) {
			t.Errorf("Publish with an over-long %s: err = %v, want ErrInvalidPack", name, err)
		}
		if _, err := l.PublishFile(ref, filepath.Join(parent, "none"), "", time.Now()); !errors.Is(err, pack.ErrInvalidPack) {
			t.Errorf("PublishFile with an over-long %s: err = %v, want ErrInvalidPack", name, err)
		}
		if err := l.ImportFile(ref, nil, nil, filepath.Join(parent, "none"), time.Now()); err == nil || !strings.Contains(err.Error(), "invalid") && !strings.Contains(err.Error(), "exact version") {
			t.Errorf("ImportFile with an over-long %s: err = %v", name, err)
		}
		if _, err := l.Reconcile(ref.Namespace, ref.Name); name != "tag" && err == nil {
			t.Errorf("Reconcile with an over-long %s succeeded", name)
		}
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 0 {
		t.Fatalf("over-long references reached the filesystem: %v", entries)
	}
}

// TestLayoutCleanTemps: every leftover of an interrupted write goes, however
// young, and nothing else does — in particular not other dot-entries.
func TestLayoutCleanTemps(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	if _, err := l.Publish(ref, buildTarball(t, ref, "x"), time.Now()); err != nil {
		t.Fatal(err)
	}
	before := treeListing(t, l.Root)

	temps := []string{
		".publish.tmp-1/x",
		"v1/packs/team/api/.index.json.tmp-123456",
		"v1/packs/team/api/.2.0.0.tmp-987/pack.tar.gz",
		"v1/packs/team/api/.2.0.0.tmp-987/sub/deeper",
		"v1/packs/team/api/1.0.0/.manifest.json.tmp-5",
		"v1/packs/team/.orphan.tmp-1",
		"_upstream/v1/packs/team/api/.origin.json.tmp-77",
	}
	keep := []string{
		".registry.lock",
		".git/config",
		".tmp",                               // no marker
		"v1/packs/team/api/.hidden-notes",    // a dot-entry, but not ours
		"v1/packs/team/api/1.0.0/x.tmp-file", // the marker without the leading dot
		"_upstream/v1/packs/team/api/origin.json",
		"_staging/upload-123",
	}
	for _, f := range append(append([]string(nil), temps...), keep...) {
		writeFile(t, filepath.Join(l.Root, f), "x")
	}

	removed, err := l.CleanTemps()
	if err != nil {
		t.Fatal(err)
	}
	if removed != 6 { // six entries: the two files of .2.0.0.tmp-987 go with their directory
		t.Errorf("removed = %d, want 6", removed)
	}
	for _, f := range temps {
		if _, err := os.Stat(filepath.Join(l.Root, f)); !os.IsNotExist(err) {
			t.Errorf("%s is still there (stat err = %v)", f, err)
		}
	}
	if got := strings.Join(treeListing(t, l.Root), "\n"); strings.Contains(got, ".tmp-") && strings.Count(got, ".tmp-") != 1 {
		t.Errorf("temp entries left:\n%s", got) // x.tmp-file is the one that stays
	}
	for _, f := range append(keep, before...) {
		if _, err := os.Stat(filepath.Join(l.Root, f)); err != nil {
			t.Errorf("%s should have been kept: %v", f, err)
		}
	}
	if removed, err := l.CleanTemps(); err != nil || removed != 0 {
		t.Fatalf("second run: removed %d, err %v", removed, err)
	}
	if removed, err := (pack.Layout{Root: filepath.Join(l.Root, "nope")}).CleanTemps(); err != nil || removed != 0 {
		t.Fatalf("absent root: removed %d, err %v", removed, err)
	}
}
