package pack_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestReconcileCorrectsAWrongIndexDigest is the regression test for an index
// that lists a version under another digest than the tarball in its
// directory: Reconcile called it consistent, and nothing ever corrected it.
func TestReconcileCorrectsAWrongIndexDigest(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	wrong := strings.Repeat("b", 64)
	setup := func(t *testing.T) (pack.Layout, map[string]string, string) {
		l := pack.Layout{Root: t.TempDir()}
		digests := publishVersions(t, l, base, "1.0.0", "1.1.0")
		indexPath := filepath.Join(l.Root, "v1/packs/team/api/index.json")
		edited := strings.Replace(mustRead(t, indexPath), digests["1.0.0"], wrong, 1)
		if !strings.Contains(edited, wrong) {
			t.Fatal("fixture: the index edit did not apply")
		}
		writeFile(t, indexPath, edited)
		return l, digests, indexPath
	}

	t.Run("Reconcile", func(t *testing.T) {
		l, digests, _ := setup(t)
		rep, err := l.Reconcile("team", "api")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(rep.Corrected, ",") != "1.0.0" || !rep.Rewritten || !rep.Notable() || len(rep.Added)+len(rep.Missing)+len(rep.Incomplete) != 0 {
			t.Fatalf("report = %+v", rep)
		}
		if !strings.Contains(rep.String(), "corrected the digest listed for 1.0.0") {
			t.Fatalf("report reads %q", rep)
		}
		ix := readIndex(t, l, "team/api")
		for _, v := range ix.Versions {
			if v.SHA256 != digests[v.Tag] {
				t.Errorf("%s: the index lists %s, the directory holds %s", v.Tag, v.SHA256, digests[v.Tag])
			}
		}
		if !ix.Versions[0].PublishedAt.Equal(base) {
			t.Errorf("the corrected entry lost its publish time: %+v", ix.Versions[0])
		}
		if rep, err := l.Reconcile("team", "api"); err != nil || rep.Notable() {
			t.Fatalf("second run: %+v, %v", rep, err)
		}
	})
	t.Run("ReconcileAll", func(t *testing.T) {
		l, _, _ := setup(t)
		reports, err := l.ReconcileAll()
		if err != nil || len(reports) != 1 || strings.Join(reports[0].Corrected, ",") != "1.0.0" {
			t.Fatalf("reports = %+v, err = %v", reports, err)
		}
	})
	t.Run("publishing the stored bytes again", func(t *testing.T) {
		l, digests, _ := setup(t)
		ref := mustRef(t, "reg.example/team/api:1.0.0")
		if _, err := l.Publish(ref, buildTarball(t, ref, "1.0.0"), time.Now()); err != nil {
			t.Fatal(err)
		}
		if ix := readIndex(t, l, "team/api"); ix.Find("1.0.0").SHA256 != digests["1.0.0"] {
			t.Fatalf("the index still lists %s for 1.0.0", ix.Find("1.0.0").SHA256)
		}
	})
	t.Run("publishing other bytes", func(t *testing.T) {
		l, _, indexPath := setup(t)
		before := mustRead(t, indexPath)
		ref := mustRef(t, "reg.example/team/api:1.0.0")
		if _, err := l.Publish(ref, buildTarball(t, ref, "not what is stored"), time.Now()); !errors.Is(err, pack.ErrVersionExists) {
			t.Fatalf("err = %v, want ErrVersionExists: the directory decides", err)
		}
		if mustRead(t, indexPath) != before {
			t.Fatal("a refused publish rewrote the index")
		}
	})
}

// TestReconcileAllWithGlobCharactersInRoot is the regression test for
// ReconcileAll building a glob from the storage root: with "[", "*", "?" or
// a backslash in the path it silently reconciled nothing (or failed with
// "syntax error in pattern").
func TestReconcileAllWithGlobCharactersInRoot(t *testing.T) {
	names := []string{"reg[1]", "reg[a-", "reg*", "reg?x", "a[b]c*d", "plain"}
	if runtime.GOOS != "windows" {
		names = append(names, `reg\x`, `reg\`)
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), name)
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Skipf("SKIPPED: a directory named %q can't be created on this filesystem (%v); the other names cover the rest", name, err)
			}
			l := pack.Layout{Root: root}
			publishVersions(t, l, time.Now(), "1.0.0")
			if err := os.Remove(filepath.Join(root, "v1/packs/team/api/index.json")); err != nil {
				t.Fatal(err)
			}
			reports, err := l.ReconcileAll()
			if err != nil {
				t.Fatal(err)
			}
			if len(reports) != 1 || reports[0].Pack != "team/api" || strings.Join(reports[0].Added, ",") != "1.0.0" {
				t.Fatalf("reports = %+v, want team/api reconciled", reports)
			}
			if ix := readIndex(t, l, "team/api"); len(ix.Versions) != 1 {
				t.Fatalf("index = %+v", ix)
			}
		})
	}
}

// TestReconcileAllReportsEveryFailure: a pack that can't be reconciled does
// not stop the others, and none of the failures is lost.
func TestReconcileAllReportsEveryFailure(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	for _, name := range []string{"team/api", "team/bad1", "team/web", "zeta/bad2"} {
		ref := mustRef(t, "reg.example/"+name+":1.0.0")
		if _, err := l.Publish(ref, buildTarball(t, ref, name), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	future := `{"schema_version":99,"name":"x","versions":[]}`
	for _, name := range []string{"team/bad1", "zeta/bad2"} {
		writeFile(t, filepath.Join(l.Root, "v1/packs", name, "index.json"), future)
	}
	for _, name := range []string{"team/api", "team/web"} {
		if err := os.Remove(filepath.Join(l.Root, "v1/packs", name, "index.json")); err != nil {
			t.Fatal(err)
		}
	}
	// Things in the tree that are not packs are passed over.
	writeFile(t, filepath.Join(l.Root, "v1/packs/README"), "not a namespace")
	writeFile(t, filepath.Join(l.Root, "v1/packs/team/NOTES"), "not a pack")
	writeFile(t, filepath.Join(l.Root, "v1/packs/Bad_Namespace/api/index.json"), "{")
	writeFile(t, filepath.Join(l.Root, "v1/packs/team/Bad..Name/index.json"), "{")

	reports, err := l.ReconcileAll()
	if err == nil {
		t.Fatal("no error for two packs with an index of a newer schema")
	}
	for _, want := range []string{"team/bad1: ", "zeta/bad2: ", "schema_version 99 is newer"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}
	if strings.Count(err.Error(), "is newer") != 2 {
		t.Errorf("err = %v, want both failures", err)
	}
	if len(reports) != 2 || reports[0].Pack != "team/api" || reports[1].Pack != "team/web" {
		t.Fatalf("reports = %+v, want the two repairable packs, sorted", reports)
	}
	for _, name := range []string{"team/bad1", "zeta/bad2"} {
		if got := mustRead(t, filepath.Join(l.Root, "v1/packs", name, "index.json")); got != future {
			t.Errorf("%s: an index of a newer schema was rewritten", name)
		}
	}
	if got := mustRead(t, filepath.Join(l.Root, "v1/packs/Bad_Namespace/api/index.json")); got != "{" {
		t.Error("a directory that is not a pack was touched")
	}
}

// versionFixture is a published version directory to damage, one condition
// at a time.
type versionFixture struct {
	dir      string // the 1.0.0 directory
	digest   string
	manifest string
}

func newVersionFixture(t *testing.T) (pack.Layout, versionFixture) {
	t.Helper()
	l := pack.Layout{Root: t.TempDir()}
	digests := publishVersions(t, l, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "1.0.0")
	dir := filepath.Join(l.Root, "v1/packs/team/api/1.0.0")
	return l, versionFixture{dir: dir, digest: digests["1.0.0"], manifest: mustRead(t, filepath.Join(dir, "manifest.json"))}
}

// TestReconcileOnlyIndexesCompleteVersions takes a version directory the
// index does not list and breaks one thing about it at a time: each makes it
// "incomplete" — left alone and not indexed — and only the intact one is
// added.
func TestReconcileOnlyIndexesCompleteVersions(t *testing.T) {
	replaceInManifest := func(old, replacement string) func(*testing.T, versionFixture) {
		return func(t *testing.T, v versionFixture) {
			if !strings.Contains(v.manifest, old) {
				t.Fatalf("fixture: the manifest has no %q:\n%s", old, v.manifest)
			}
			writeFile(t, filepath.Join(v.dir, "manifest.json"), strings.Replace(v.manifest, old, replacement, 1))
		}
	}
	remove := func(name string) func(*testing.T, versionFixture) {
		return func(t *testing.T, v versionFixture) {
			if err := os.Remove(filepath.Join(v.dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	asDirectory := func(name string) func(*testing.T, versionFixture) {
		return func(t *testing.T, v versionFixture) {
			remove(name)(t, v)
			if err := os.Mkdir(filepath.Join(v.dir, name), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, damage := range map[string]func(*testing.T, versionFixture){
		"intact":                  nil,
		"no tarball":              remove("pack.tar.gz"),
		"no manifest":             remove("manifest.json"),
		"no info":                 remove("info.json"),
		"tarball is a directory":  asDirectory("pack.tar.gz"),
		"manifest is a directory": asDirectory("manifest.json"),
		"info is a directory":     asDirectory("info.json"),
		"manifest unparseable":    func(t *testing.T, v versionFixture) { writeFile(t, filepath.Join(v.dir, "manifest.json"), "{") },
		"manifest over the size cap": func(t *testing.T, v versionFixture) {
			writeFile(t, filepath.Join(v.dir, "manifest.json"), v.manifest+strings.Repeat(" ", pack.MaxManifestBytes))
		},
		"manifest of another pack":     replaceInManifest(`"name": "team/api"`, `"name": "team/other"`),
		"manifest of another tag":      replaceInManifest(`"tag": "1.0.0"`, `"tag": "1.0.1"`),
		"manifest without a tarball":   replaceInManifest(`"tarball": {`, `"tarbal": {`),
		"manifest with a bad digest":   func(t *testing.T, v versionFixture) { replaceInManifest(v.digest, v.digest[:60])(t, v) },
		"manifest with another digest": func(t *testing.T, v versionFixture) { replaceInManifest(v.digest, strings.Repeat("c", 64))(t, v) },
		"manifest with another size":   replaceInManifest(`"size_bytes": `, `"size_bytes": 1`),
		"tarball changed, same size": func(t *testing.T, v versionFixture) {
			path := filepath.Join(v.dir, "pack.tar.gz")
			data := []byte(mustRead(t, path))
			data[len(data)/2] ^= 0xff
			writeFile(t, path, string(data))
		},
	} {
		t.Run(name, func(t *testing.T) {
			l, v := newVersionFixture(t)
			indexPath := filepath.Join(l.Root, "v1/packs/team/api/index.json")
			writeFile(t, indexPath, `{"schema_version":1,"name":"team/api","versions":[]}`)
			if damage != nil {
				damage(t, v)
			}
			rep, err := l.Reconcile("team", "api")
			if err != nil {
				t.Fatal(err)
			}
			ix := readIndex(t, l, "team/api")
			if damage == nil {
				if strings.Join(rep.Added, ",") != "1.0.0" || len(rep.Incomplete) != 0 || len(ix.Versions) != 1 || ix.Versions[0].SHA256 != v.digest {
					t.Fatalf("report = %+v, index = %+v", rep, ix)
				}
				return
			}
			if len(rep.Added) != 0 || strings.Join(rep.Incomplete, ",") != "1.0.0" || len(ix.Versions) != 0 {
				t.Fatalf("report = %+v, index = %+v; want the directory left out as incomplete", rep, ix)
			}
			if !strings.Contains(rep.String(), "incomplete directories left alone: 1.0.0") {
				t.Fatalf("report reads %q", rep)
			}
		})
	}

	// A directory whose name is not a version is never one, whatever it
	// holds — even a manifest that agrees with the name.
	for _, name := range []string{"latest", "1.0", "1.0.0+build"} {
		l, v := newVersionFixture(t)
		packDir := filepath.Dir(v.dir)
		writeFile(t, filepath.Join(v.dir, "manifest.json"), strings.Replace(v.manifest, `"tag": "1.0.0"`, `"tag": "`+name+`"`, 1))
		if err := os.Rename(v.dir, filepath.Join(packDir, name)); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(packDir, "index.json"), `{"schema_version":1,"name":"team/api","versions":[]}`)
		rep, err := l.Reconcile("team", "api")
		if err != nil || len(rep.Added) != 0 || strings.Join(rep.Incomplete, ",") != name {
			t.Fatalf("%s: report = %+v, err = %v", name, rep, err)
		}
	}
}

// TestReconcileReportsListedVersionsThatCannotBeServed: for a version the
// index lists, each of the three served files has to be there, as a file.
func TestReconcileReportsListedVersionsThatCannotBeServed(t *testing.T) {
	for _, name := range []string{"pack.tar.gz", "manifest.json", "info.json"} {
		for _, how := range []string{"missing", "a directory"} {
			t.Run(name+" "+how, func(t *testing.T) {
				l, v := newVersionFixture(t)
				if err := os.Remove(filepath.Join(v.dir, name)); err != nil {
					t.Fatal(err)
				}
				if how == "a directory" {
					if err := os.Mkdir(filepath.Join(v.dir, name), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				rep, err := l.Reconcile("team", "api")
				if err != nil || strings.Join(rep.Missing, ",") != "1.0.0" || len(rep.Corrected) != 0 {
					t.Fatalf("report = %+v, err = %v", rep, err)
				}
				if ix := readIndex(t, l, "team/api"); ix.Find("1.0.0") == nil || ix.Find("1.0.0").SHA256 != v.digest {
					t.Fatalf("the entry was dropped or changed: %+v", ix)
				}
			})
		}
	}
}

// TestReconcileRepairsWhatAnIndexMayNotSay: entries that are not versions,
// or are listed twice, and an index of an older schema or of another pack.
func TestReconcileRepairsWhatAnIndexMayNotSay(t *testing.T) {
	entry := func(tag, digest string) string {
		return fmt.Sprintf(`{"tag":%q,"published_at":"2026-01-01T00:00:00Z","sha256":%q}`, tag, digest)
	}
	for name, tc := range map[string]struct {
		index   func(digest string) string
		problem string
	}{
		"an invalid tag": {func(d string) string {
			return `{"schema_version":1,"name":"team/api","versions":[` + entry("1.0.0", d) + `,` + entry("not-a-version", d) + `]}`
		}, "listing invalid or duplicate tags"},
		"a tag with build metadata": {func(d string) string {
			return `{"schema_version":1,"name":"team/api","versions":[` + entry("1.0.0", d) + `,` + entry("1.0.0+b", d) + `]}`
		}, "listing invalid or duplicate tags"},
		"a duplicate tag": {func(d string) string {
			return `{"schema_version":1,"name":"team/api","versions":[` + entry("1.0.0", d) + `,` + entry("1.0.0", strings.Repeat("e", 64)) + `]}`
		}, "listing invalid or duplicate tags"},
		"an older schema": {func(d string) string {
			return `{"schema_version":0,"name":"team/api","versions":[` + entry("1.0.0", d) + `]}`
		}, "of unsupported schema_version 0"},
		"another pack's index": {func(d string) string {
			return `{"schema_version":1,"name":"team/other","versions":[` + entry("9.9.9", d) + `]}`
		}, `the index of "team/other"`},
		"empty":          {func(string) string { return "" }, "empty"},
		"not JSON":       {func(string) string { return "{" }, "unparseable"},
		"duplicate keys": {func(d string) string { return `{"schema_version":1,"name":"team/api","name":"team/api","versions":[]}` }, "unparseable"},
	} {
		t.Run(name, func(t *testing.T) {
			l, v := newVersionFixture(t)
			indexPath := filepath.Join(l.Root, "v1/packs/team/api/index.json")
			writeFile(t, indexPath, tc.index(v.digest))
			rep, err := l.Reconcile("team", "api")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(rep.IndexProblem, tc.problem) || !rep.Rewritten || !strings.Contains(rep.String(), "index.json was "+tc.problem) {
				t.Fatalf("report = %+v (%s), want the problem %q", rep, rep, tc.problem)
			}
			ix := readIndex(t, l, "team/api")
			if ix.Name != "team/api" || len(ix.Versions) != 1 || ix.Versions[0].Tag != "1.0.0" || ix.Versions[0].SHA256 != v.digest || ix.Latest != "1.0.0" {
				t.Fatalf("index = %+v, want exactly the stored version", ix)
			}
		})
	}
}

// TestReconcileRefusesAnIndexOverTheVersionLimit: adding what the
// directories hold must not produce an index no client reads.
func TestReconcileRefusesAnIndexOverTheVersionLimit(t *testing.T) {
	l, v := newVersionFixture(t)
	indexPath := filepath.Join(l.Root, "v1/packs/team/api/index.json")
	var b strings.Builder
	b.WriteString(`{"schema_version":1,"name":"team/api","versions":[`)
	for i := 0; i < pack.MaxIndexVersions; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"tag":"0.0.%d","published_at":"2026-01-01T00:00:00Z","sha256":%q}`, i, v.digest)
	}
	b.WriteString("]}")
	writeFile(t, indexPath, b.String())
	_, err := l.Reconcile("team", "api")
	if err == nil || !strings.Contains(err.Error(), "would list 10001 versions, over the limit of 10000") {
		t.Fatalf("err = %v", err)
	}
	if mustRead(t, indexPath) != b.String() {
		t.Fatal("the index was rewritten")
	}
}

// TestPublishIndexesWhatACrashLeftUnlisted: the quick reconcile that runs on
// every publish looks at the directories as soon as one of them is not in
// the index — and only then.
func TestPublishIndexesWhatACrashLeftUnlisted(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := pack.Layout{Root: t.TempDir()}
	digests := publishVersions(t, l, base, "1.0.0", "1.1.0")
	indexPath := filepath.Join(l.Root, "v1/packs/team/api/index.json")
	// The crash: 1.1.0's directory is complete, the index is from before it.
	writeFile(t, indexPath, fmt.Sprintf(`{"schema_version":1,"name":"team/api","latest":"1.0.0","versions":[{"tag":"1.0.0","published_at":"2026-01-01T00:00:00Z","sha256":%q}]}`, digests["1.0.0"]))
	ref := mustRef(t, "reg.example/team/api:1.2.0")
	if _, err := l.Publish(ref, buildTarball(t, ref, "1.2.0"), base.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ix := readIndex(t, l, "team/api")
	if len(ix.Versions) != 3 || ix.Find("1.1.0") == nil || ix.Find("1.1.0").SHA256 != digests["1.1.0"] || ix.Latest != "1.2.0" {
		t.Fatalf("index = %+v, want 1.1.0 back in it", ix)
	}

	// With nothing unlisted a publish does not go looking: a listed version
	// whose files are gone is Reconcile's to report, not a publish's to
	// trip over (and its tarball is not hashed on every publish).
	if err := os.RemoveAll(filepath.Join(l.Root, "v1/packs/team/api/1.0.0")); err != nil {
		t.Fatal(err)
	}
	ref = mustRef(t, "reg.example/team/api:1.3.0")
	if _, err := l.Publish(ref, buildTarball(t, ref, "1.3.0"), base.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if ix := readIndex(t, l, "team/api"); len(ix.Versions) != 4 || ix.Find("1.0.0") == nil {
		t.Fatalf("index = %+v", ix)
	}
}

// TestReconcileOfAPackThatWasNeverPublished creates nothing.
func TestReconcileOfAPackThatWasNeverPublished(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	rep, err := l.Reconcile("team", "nothing")
	if err != nil || rep.Notable() || rep.Pack != "team/nothing" {
		t.Fatalf("report = %+v, err = %v", rep, err)
	}
	if entries, _ := os.ReadDir(l.Root); len(entries) != 0 {
		t.Fatalf("Reconcile created %v", entries)
	}
	if _, err := l.Reconcile("Team", "x"); err == nil {
		t.Fatal("an invalid pack name was accepted")
	}
}

// TestReconcileReportsAReplacedTarballAsDamaged is the regression test for
// Reconcile "correcting" the index to whatever pack.tar.gz is on disk: with
// the tarball replaced and manifest.json intact, the directory no longer
// vouches for itself, so the index keeps the digest the version was
// published with and the version is reported as Damaged, not Corrected.
func TestReconcileReportsAReplacedTarballAsDamaged(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	digests := publishVersions(t, l, time.Now(), "1.0.0", "1.1.0")
	indexPath := filepath.Join(l.Root, "v1/packs/team/api/index.json")
	before := mustRead(t, indexPath)
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	other := buildTarball(t, ref, "someone else's bytes")
	if err := os.WriteFile(filepath.Join(l.Root, "v1/packs/team/api/1.0.0", pack.TarballName), other, 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := l.Reconcile("team", "api")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rep.Damaged, ",") != "1.0.0" || len(rep.Corrected) != 0 || rep.Rewritten || !rep.Notable() {
		t.Fatalf("report = %+v, want 1.0.0 damaged and nothing corrected", rep)
	}
	if !strings.Contains(rep.String(), "damaged (tarball does not match its manifest.json): 1.0.0") {
		t.Fatalf("report reads %q", rep)
	}
	if mustRead(t, indexPath) != before {
		t.Fatal("the index was rewritten for a damaged version")
	}
	ix := readIndex(t, l, "team/api")
	if got := ix.Find("1.0.0").SHA256; got != digests["1.0.0"] {
		t.Fatalf("the index lists %s for 1.0.0, want the published %s", got, digests["1.0.0"])
	}
}
