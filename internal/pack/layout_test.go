package pack_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

func buildTarball(t *testing.T, ref pack.Reference, body string) []byte {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "pack.yaml"), "description: d\n")
	writeFile(t, filepath.Join(dir, "mockly.yaml"), fmt.Sprintf(`
protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: m
        request: {method: GET, path: /x}
        response: {status: 200, body: %q}
`, body))
	res, err := pack.Build(dir, ref, pack.BuildOptions{OutputPath: filepath.Join(dir, "p.tar.gz")})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(res.TarballPath)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func mustRef(t *testing.T, s string) pack.Reference {
	t.Helper()
	r, err := pack.ParseReference(s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestLayoutPublishWritesReadPath(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	tb := buildTarball(t, ref, "one")
	m, err := l.Publish(ref, tb, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(tb)
	if m.Tarball == nil || m.Tarball.SHA256 != hex.EncodeToString(sum[:]) || m.Tarball.SizeBytes != int64(len(tb)) {
		t.Fatalf("served manifest tarball = %+v", m.Tarball)
	}

	base := filepath.Join(l.Root, "v1/packs/team/api")
	for _, f := range []string{"index.json", "1.0.0/manifest.json", "1.0.0/info.json", "1.0.0/pack.tar.gz"} {
		if _, err := os.Stat(filepath.Join(base, f)); err != nil {
			t.Errorf("missing %s: %v", f, err)
		}
	}
	var ix pack.Index
	data, _ := os.ReadFile(filepath.Join(base, "index.json"))
	if err := json.Unmarshal(data, &ix); err != nil {
		t.Fatal(err)
	}
	if ix.Name != "team/api" || ix.Latest != "1.0.0" || len(ix.Versions) != 1 {
		t.Fatalf("index = %+v", ix)
	}
	// Host-agnostic: nothing served mentions the registry host.
	for _, f := range []string{"index.json", "1.0.0/manifest.json", "1.0.0/info.json"} {
		b, _ := os.ReadFile(filepath.Join(base, f))
		if bytes.Contains(b, []byte("reg.example")) {
			t.Errorf("%s embeds the registry host", f)
		}
	}
}

func TestLayoutPublishIsImmutable(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	tb := buildTarball(t, ref, "one")
	if _, err := l.Publish(ref, tb, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Publish(ref, tb, time.Now()); err != nil {
		t.Fatalf("identical re-publish should be a no-op: %v", err)
	}
	if _, err := l.Publish(ref, buildTarball(t, ref, "two"), time.Now()); !errors.Is(err, pack.ErrVersionExists) {
		t.Fatalf("different content: err = %v, want ErrVersionExists", err)
	}
}

func TestLayoutPublishLatestPrefersStable(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	for _, tag := range []string{"1.0.0", "2.0.0-rc.1", "1.1.0"} {
		ref := mustRef(t, "reg.example/team/api:"+tag)
		if _, err := l.Publish(ref, buildTarball(t, ref, tag), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	var ix pack.Index
	data, _ := os.ReadFile(filepath.Join(l.Root, "v1/packs/team/api/index.json"))
	if err := json.Unmarshal(data, &ix); err != nil {
		t.Fatal(err)
	}
	if ix.Latest != "1.1.0" {
		t.Fatalf("latest = %s, want 1.1.0", ix.Latest)
	}
}

func TestLayoutPublishRejectsMismatchedRefAndRanges(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	built := mustRef(t, "reg.example/team/api:1.0.0")
	tb := buildTarball(t, built, "x")
	if _, err := l.Publish(mustRef(t, "reg.example/team/other:1.0.0"), tb, time.Now()); err == nil || !strings.Contains(err.Error(), "built as") {
		t.Fatalf("other name: err = %v", err)
	}
	if _, err := l.Publish(mustRef(t, "reg.example/team/api:2.0.0"), tb, time.Now()); err == nil {
		t.Fatal("other tag: expected error")
	}
	if _, err := l.Publish(mustRef(t, "reg.example/team/api:^1.0.0"), tb, time.Now()); err == nil {
		t.Fatal("range tag: expected error")
	}
}

// tarEntry is one entry for a hand-crafted (possibly malicious) archive.
type tarEntry struct {
	name     string
	body     string
	typeflag byte
}

func craftTarball(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tf}
		if tf == tar.TypeSymlink {
			hdr.Size, hdr.Linkname = 0, "/etc/passwd"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if tf == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// validEntries returns a well-formed pack archive plus extra source entries.
// Extra regular files are listed in CHECKSUMS.sha256 with correct digests, so
// a rejection can only come from the specific check a test case targets.
func validEntries(extra ...tarEntry) []tarEntry {
	return entriesWithChecksums(append([]tarEntry{{name: "mockly.yaml", body: "protocols: {}\n"}}, extra...))
}

func entriesWithChecksums(sources []tarEntry) []tarEntry {
	var sums strings.Builder
	for _, e := range sources {
		if e.typeflag == 0 || e.typeflag == tar.TypeReg {
			sum := sha256.Sum256([]byte(e.body))
			fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(sum[:]), e.name)
		}
	}
	return append([]tarEntry{
		{name: "manifest.json", body: `{"schema_version":1,"name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{}}`},
		{name: "info.json", body: `{"schema_version":1,"name":"team/api","tag":"1.0.0"}`},
		{name: "CHECKSUMS.sha256", body: sums.String()},
	}, sources...)
}

func TestReadArchiveAcceptsValid(t *testing.T) {
	a, err := pack.ReadArchive(craftTarball(t, validEntries()))
	if err != nil {
		t.Fatal(err)
	}
	if a.Manifest.Entrypoint != "mockly.yaml" || len(a.Files) != 1 {
		t.Fatalf("archive = %+v", a)
	}
}

func TestReadArchiveRejectsUnsafeOrInconsistent(t *testing.T) {
	cases := map[string][]tarEntry{
		"path traversal":   validEntries(tarEntry{name: "../evil", body: "x"}),
		"nested traversal": validEntries(tarEntry{name: "a/../../evil", body: "x"}),
		"dotdot in name":   validEntries(tarEntry{name: "a..b.json", body: "x"}),
		"absolute path":    validEntries(tarEntry{name: "/etc/evil", body: "x"}),
		"backslash path":   validEntries(tarEntry{name: `..\\evil`, body: "x"}),
		"symlink":          validEntries(tarEntry{name: "link", typeflag: tar.TypeSymlink}),
		"duplicate entry":  validEntries(tarEntry{name: "mockly.yaml", body: "protocols: {}\n"}),
		"missing manifest": validEntries()[1:],
	}
	unlisted := validEntries()
	unlisted = append(unlisted, tarEntry{name: "extra.txt", body: "x"})
	cases["unlisted file"] = unlisted
	bad := validEntries()
	bad[len(bad)-1].body = "tampered\n"
	cases["checksum mismatch"] = bad
	missingEntrypoint := entriesWithChecksums([]tarEntry{{name: "other.yaml", body: "x"}})
	cases["entrypoint not bundled"] = missingEntrypoint

	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := pack.ReadArchive(craftTarball(t, entries)); err == nil {
				t.Fatal("expected rejection")
			}
		})
	}
	if _, err := pack.ReadArchive([]byte("not gzip")); err == nil {
		t.Fatal("non-gzip: expected rejection")
	}
}

func TestLayoutImportStoresUpstreamBytesVerified(t *testing.T) {
	src := pack.Layout{Root: t.TempDir()}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	tb := buildTarball(t, ref, "one")
	published := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if _, err := src.Publish(ref, tb, published); err != nil {
		t.Fatal(err)
	}
	read := func(file string) []byte {
		data, err := os.ReadFile(src.VersionFile(ref, ref.Tag, file))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	manifest, info := read("manifest.json"), read("info.json")

	dst := pack.Layout{Root: t.TempDir()}
	otherRef := mustRef(t, "reg.example/team/other:1.0.0")
	for name, tc := range map[string]struct {
		ref                     pack.Reference
		manifest, info, tarball []byte
	}{
		"wrong ref":            {otherRef, manifest, info, tb},
		"tampered tarball":     {ref, manifest, info, buildTarball(t, ref, "evil")},
		"info for another":     {ref, manifest, bytes.Replace(info, []byte(`"team/api"`), []byte(`"team/other"`), 1), tb},
		"manifest for another": {ref, bytes.Replace(manifest, []byte(`"team/api"`), []byte(`"team/other"`), 1), info, tb},
		"garbage manifest":     {ref, []byte("{"), info, tb},
		"manifest no digest":   {ref, bytes.Replace(manifest, []byte(`"tarball"`), []byte(`"x_tarball"`), 1), info, tb},
	} {
		if err := importBytes(t, dst, tc.ref, tc.manifest, tc.info, tc.tarball, published); err == nil {
			t.Errorf("%s: import accepted", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dst.Root, "v1")); !os.IsNotExist(err) {
		t.Fatalf("rejected imports wrote files: %v", err)
	}

	if err := importBytes(t, dst, ref, manifest, info, tb, published); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"manifest.json", "info.json", "pack.tar.gz"} {
		got, _ := os.ReadFile(dst.VersionFile(ref, ref.Tag, f))
		if !bytes.Equal(got, read(f)) {
			t.Fatalf("imported %s is not byte-identical", f)
		}
	}
	ix, err := dst.ReadIndex("team", "api")
	if err != nil || ix.Latest != "1.0.0" || !ix.Find("1.0.0").PublishedAt.Equal(published) {
		t.Fatalf("index after import: %+v, %v", ix, err)
	}
	// Idempotent.
	if err := importBytes(t, dst, ref, manifest, info, tb, published); err != nil {
		t.Fatalf("re-import: %v", err)
	}
}

func TestLayoutSummaries(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	for _, s := range []string{"reg.example/b/api:1.0.0", "reg.example/a/api:1.0.0", "reg.example/a/api:2.0.0"} {
		r := mustRef(t, s)
		if _, err := l.Publish(r, buildTarball(t, r, s), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// A stray directory doesn't break listing.
	if err := os.MkdirAll(filepath.Join(l.Root, "v1", "packs", "junk", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(l.Root, "v1", "packs", "junk", "x", "index.json"), "not json")

	got, err := l.Summaries()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "a/api" || got[0].Latest != "2.0.0" || got[0].Versions != 2 ||
		got[0].Description != "d" || strings.Join(got[0].Protocols, ",") != "http" || got[1].Name != "b/api" {
		t.Fatalf("summaries = %+v", got)
	}
}

func readIndex(t *testing.T, l pack.Layout, name string) pack.Index {
	t.Helper()
	var ix pack.Index
	data, err := os.ReadFile(filepath.Join(l.Root, "v1/packs", name, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &ix); err != nil {
		t.Fatal(err)
	}
	return ix
}

// TestLayoutPublishValidatesRef is the regression test for a hand-built
// Reference whose tag (or name) climbs out of the layout root.
func TestLayoutPublishValidatesRef(t *testing.T) {
	parent := t.TempDir()
	l := pack.Layout{Root: filepath.Join(parent, "a", "b", "root")}
	tb := buildTarball(t, mustRef(t, "reg.example/team/api:1.0.0"), "x")
	for name, ref := range map[string]pack.Reference{
		"traversal tag":       {Host: "reg.example", Namespace: "team", Name: "api", Tag: "../../../../escaped"},
		"traversal namespace": {Host: "reg.example", Namespace: "..", Name: "api", Tag: "1.0.0"},
		"traversal name":      {Host: "reg.example", Namespace: "team", Name: "../../x", Tag: "1.0.0"},
		"separator in name":   {Host: "reg.example", Namespace: "team", Name: "a/b", Tag: "1.0.0"},
		"empty tag":           {Host: "reg.example", Namespace: "team", Name: "api"},
		"latest":              {Host: "reg.example", Namespace: "team", Name: "api", Tag: "latest"},
		"dot-prefixed tag":    {Host: "reg.example", Namespace: "team", Name: "api", Tag: ".1.0.0"},
	} {
		if _, err := l.Publish(ref, tb, time.Now()); !errors.Is(err, pack.ErrInvalidPack) {
			t.Errorf("%s: err = %v, want ErrInvalidPack", name, err)
		}
	}
	// Nothing at all was written, inside the root or out of it.
	if entries, _ := os.ReadDir(parent); len(entries) != 0 {
		t.Fatalf("rejected publishes wrote %v under %s", entries, parent)
	}
}

func TestLayoutPublishLeavesACompleteReadableVersionDir(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	if _, err := l.Publish(ref, buildTarball(t, ref, "one"), time.Now()); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(l.Root, "v1/packs/team/api")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != ".publish.lock 1.0.0 index.json" {
		t.Fatalf("pack dir holds %v, want just the version, the index and the write lock (no temp leftovers)", names)
	}
	// A static file server running as another user must be able to read it.
	if fi, _ := os.Stat(filepath.Join(dir, "1.0.0")); posixPerms && fi.Mode().Perm() != 0o755 {
		t.Errorf("version dir mode = %o, want 755", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(filepath.Join(dir, "1.0.0", "pack.tar.gz")); posixPerms && fi.Mode().Perm() != 0o644 {
		t.Errorf("tarball mode = %o, want 644", fi.Mode().Perm())
	}
}

// TestLayoutPublishVersionDirIsAuthoritative covers a crash between writing
// the version directory and rewriting index.json: the directory alone makes
// the version published and immutable, and re-publishing repairs the index.
func TestLayoutPublishVersionDirIsAuthoritative(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	tb := buildTarball(t, ref, "one")
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	first, err := l.Publish(ref, tb, when)
	if err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(l.Root, "v1/packs/team/api/index.json")
	if err := os.Remove(indexPath); err != nil { // as if the index write never happened
		t.Fatal(err)
	}

	if _, err := l.Publish(ref, buildTarball(t, ref, "two"), time.Now()); !errors.Is(err, pack.ErrVersionExists) {
		t.Fatalf("different content for an unindexed version dir: err = %v, want ErrVersionExists", err)
	}
	// The rejected publish still put the stored version back in the index:
	// reads are repaired by the first write that notices.
	if ix := readIndex(t, l, "team/api"); len(ix.Versions) != 1 || ix.Versions[0].SHA256 != first.Tarball.SHA256 {
		t.Fatalf("index after a rejected publish = %+v, want the stored 1.0.0 re-listed", ix)
	}
	if err := os.Remove(indexPath); err != nil {
		t.Fatal(err)
	}

	again, err := l.Publish(ref, tb, time.Now())
	if err != nil {
		t.Fatalf("identical re-publish: %v", err)
	}
	if again.Tarball == nil || again.Tarball.SHA256 != first.Tarball.SHA256 {
		t.Fatalf("re-publish returned manifest %+v", again)
	}
	ix := readIndex(t, l, "team/api")
	if len(ix.Versions) != 1 || ix.Versions[0].Tag != "1.0.0" || ix.Versions[0].SHA256 != first.Tarball.SHA256 || ix.Latest != "1.0.0" {
		t.Fatalf("index not repaired: %+v", ix)
	}

	// Publishing another version keeps both.
	ref2 := mustRef(t, "reg.example/team/api:1.1.0")
	if _, err := l.Publish(ref2, buildTarball(t, ref2, "three"), time.Now()); err != nil {
		t.Fatal(err)
	}
	if ix := readIndex(t, l, "team/api"); len(ix.Versions) != 2 || ix.Latest != "1.1.0" {
		t.Fatalf("index = %+v", ix)
	}
}

func TestLayoutPublishRecoversFromPartialVersionDirs(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	tb := buildTarball(t, ref, "one")

	// A directory with no tarball never served anything: it is replaced.
	l := pack.Layout{Root: t.TempDir()}
	verDir := filepath.Join(l.Root, "v1/packs/team/api/1.0.0")
	writeFile(t, filepath.Join(verDir, "manifest.json"), "{half written")
	if _, err := l.Publish(ref, tb, time.Now()); err != nil {
		t.Fatalf("over a tarball-less directory: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(verDir, "pack.tar.gz")); !bytes.Equal(got, tb) {
		t.Fatal("tarball not stored")
	}

	// A directory with the tarball but no metadata is completed by the same
	// bytes and stays closed to any others.
	l = pack.Layout{Root: t.TempDir()}
	verDir = filepath.Join(l.Root, "v1/packs/team/api/1.0.0")
	writeFile(t, filepath.Join(verDir, "pack.tar.gz"), string(tb))
	if _, err := l.Publish(ref, buildTarball(t, ref, "two"), time.Now()); !errors.Is(err, pack.ErrVersionExists) {
		t.Fatalf("different bytes: err = %v, want ErrVersionExists", err)
	}
	if _, err := l.Publish(ref, tb, time.Now()); err != nil {
		t.Fatalf("same bytes: %v", err)
	}
	for _, f := range []string{"manifest.json", "info.json"} {
		if _, err := os.Stat(filepath.Join(verDir, f)); err != nil {
			t.Errorf("%s not restored: %v", f, err)
		}
	}
	if ix := readIndex(t, l, "team/api"); len(ix.Versions) != 1 {
		t.Fatalf("index = %+v", ix)
	}

	// An index entry whose files are gone is a storage fault, not something
	// a publish may paper over with new content.
	if err := os.RemoveAll(verDir); err != nil {
		t.Fatal(err)
	}
	_, err := l.Publish(ref, buildTarball(t, ref, "two"), time.Now())
	if err == nil || errors.Is(err, pack.ErrInvalidPack) || !strings.Contains(err.Error(), "inconsistent") {
		t.Fatalf("indexed version with no files: err = %v, want a storage-inconsistency error", err)
	}
}

// TestLayoutPublishConcurrent is the regression test for concurrent publishes
// of different versions each rewriting index.json from a stale read, leaving
// an index that listed only one of them. Run with -race.
func TestLayoutPublishConcurrent(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	const n = 20
	refs := make([]pack.Reference, n)
	tarballs := make([][]byte, n)
	for i := range refs {
		refs[i] = mustRef(t, fmt.Sprintf("reg.example/team/api:1.%d.0", i))
		tarballs[i] = buildTarball(t, refs[i], fmt.Sprint(i))
	}

	errs := make([]error, 2*n)
	var wg sync.WaitGroup
	for i := 0; i < 2*n; i++ { // every version twice: the duplicates must be no-ops
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Separate Layout values, as separate request handlers would use.
			_, errs[i] = pack.Layout{Root: l.Root}.Publish(refs[i%n], tarballs[i%n], time.Now())
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("publish %s: %v", refs[i%n], err)
		}
	}
	ix := readIndex(t, l, "team/api")
	if len(ix.Versions) != n {
		t.Fatalf("index lists %d versions, want %d", len(ix.Versions), n)
	}
	if ix.Latest != "1.19.0" {
		t.Errorf("latest = %s, want 1.19.0", ix.Latest)
	}
}

// packWithMetadata hand-crafts an otherwise valid pack tarball around the
// given manifest.json and info.json bodies.
func packWithMetadata(t *testing.T, manifestJSON, infoJSON string) []byte {
	t.Helper()
	entries := validEntries()
	for i := range entries {
		switch entries[i].name {
		case "manifest.json":
			entries[i].body = manifestJSON
		case "info.json":
			entries[i].body = infoJSON
		}
	}
	return craftTarball(t, entries)
}

const (
	okManifestJSON = `{"schema_version":1,"name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{}}`
	okInfoJSON     = `{"schema_version":1,"name":"team/api","tag":"1.0.0"}`
)

// TestLayoutPublishEnforcesMetadataSizeCaps is the regression test for a
// publish succeeding with a manifest.json larger than any client will read,
// burning the immutable tag on a version nobody can fetch.
func TestLayoutPublishEnforcesMetadataSizeCaps(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	paths := make([]string, 6000)
	for i := range paths {
		paths[i] = fmt.Sprintf(`"/api/v1/some/fairly/long/resource/path/%05d"`, i)
	}
	bigManifest := `{"schema_version":1,"name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{"http":[{"port":8080,"paths":[` +
		strings.Join(paths, ",") + `]}]}}`
	bigInfo := `{"schema_version":1,"name":"team/api","tag":"1.0.0","description":"` + strings.Repeat("d", 4<<20) + `"}`

	for name, tb := range map[string][]byte{
		"manifest.json": packWithMetadata(t, bigManifest, okInfoJSON),
		"info.json":     packWithMetadata(t, okManifestJSON, bigInfo),
	} {
		l := pack.Layout{Root: t.TempDir()}
		_, err := l.Publish(ref, tb, time.Now())
		if !errors.Is(err, pack.ErrInvalidPack) || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "limit") {
			t.Errorf("oversized %s: err = %v, want ErrInvalidPack naming it and the limit", name, err)
		}
		if entries, _ := os.ReadDir(l.Root); len(entries) != 0 {
			t.Errorf("oversized %s: a rejected publish wrote %v", name, entries)
		}
	}

	// The same pack with sane metadata publishes.
	l := pack.Layout{Root: t.TempDir()}
	if _, err := l.Publish(ref, packWithMetadata(t, okManifestJSON, okInfoJSON), time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestLayoutPublishRequiresInfoToNameTheRef(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	for name, info := range map[string]string{
		"other name": `{"schema_version":1,"name":"team/other","tag":"1.0.0"}`,
		"other tag":  `{"schema_version":1,"name":"team/api","tag":"9.9.9"}`,
	} {
		l := pack.Layout{Root: t.TempDir()}
		_, err := l.Publish(ref, packWithMetadata(t, okManifestJSON, info), time.Now())
		if !errors.Is(err, pack.ErrInvalidPack) || !strings.Contains(err.Error(), "info.json") {
			t.Errorf("%s: err = %v, want ErrInvalidPack about info.json", name, err)
		}
	}
}

// TestLayoutPublishTagsAreCaseInsensitivelyUnique: 1.0.0-RC1 and 1.0.0-rc1
// are different semver versions but the same directory on a case-insensitive
// filesystem, so only the first may be published.
func TestLayoutPublishTagsAreCaseInsensitivelyUnique(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	lower := mustRef(t, "reg.example/team/api:1.0.0-rc1")
	tb := buildTarball(t, lower, "rc")
	if _, err := l.Publish(lower, tb, time.Now()); err != nil {
		t.Fatal(err)
	}
	upper := mustRef(t, "reg.example/team/api:1.0.0-RC1")
	_, err := l.Publish(upper, buildTarball(t, upper, "rc"), time.Now())
	if !errors.Is(err, pack.ErrVersionExists) || !strings.Contains(err.Error(), "1.0.0-rc1") {
		t.Fatalf("case-colliding tag: err = %v, want ErrVersionExists naming 1.0.0-rc1", err)
	}
	if _, err := l.Publish(lower, tb, time.Now()); err != nil {
		t.Fatalf("exact re-publish: %v", err)
	}
	if ix := readIndex(t, l, "team/api"); len(ix.Versions) != 1 {
		t.Fatalf("index = %+v", ix)
	}

	// The collision is caught from the index alone, too (e.g. a version
	// directory on a filesystem that already folded the name).
	if err := os.Rename(filepath.Join(l.Root, "v1/packs/team/api/1.0.0-rc1"), filepath.Join(l.Root, "v1/packs/team/api/.moved")); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Publish(upper, buildTarball(t, upper, "rc"), time.Now()); !errors.Is(err, pack.ErrVersionExists) {
		t.Fatalf("case-colliding tag known only from the index: err = %v", err)
	}
}

// importFiles publishes ref into a scratch layout and returns the three files
// an upstream registry would serve for it.
func importFiles(t *testing.T, ref pack.Reference, body string) (manifest, info, tarball []byte) {
	t.Helper()
	src := pack.Layout{Root: t.TempDir()}
	tarball = buildTarball(t, ref, body)
	if _, err := src.Publish(ref, tarball, time.Now()); err != nil {
		t.Fatal(err)
	}
	read := func(file string) []byte {
		data, err := os.ReadFile(src.VersionFile(ref, ref.Tag, file))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	return read("manifest.json"), read("info.json"), tarball
}

// TestLayoutImportIsAsStrictAsPublish is the regression test for Import
// (mirror pulls) bypassing everything Publish enforces: the per-pack lock,
// the complete-directory rename, the metadata size caps, the ref grammar and
// the case-insensitive tag check.
func TestLayoutImportIsAsStrictAsPublish(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0-rc1")
	manifest, info, tb := importFiles(t, ref, "one")

	t.Run("size caps", func(t *testing.T) {
		l := pack.Layout{Root: t.TempDir()}
		pad := func(doc []byte, n int) []byte { // valid JSON, just too big
			return append(bytes.TrimSuffix(bytes.TrimSpace(doc), []byte("}")), []byte(`,"x":"`+strings.Repeat("p", n)+`"}`)...)
		}
		if err := importBytes(t, l, ref, pad(manifest, 256<<10), info, tb, time.Now()); err == nil || !strings.Contains(err.Error(), "limit") {
			t.Errorf("oversized manifest.json: err = %v", err)
		}
		if err := importBytes(t, l, ref, manifest, pad(info, 4<<20), tb, time.Now()); err == nil || !strings.Contains(err.Error(), "limit") {
			t.Errorf("oversized info.json: err = %v", err)
		}
		if entries, _ := os.ReadDir(l.Root); len(entries) != 0 {
			t.Errorf("a rejected import wrote %v", entries)
		}
	})

	t.Run("ref grammar", func(t *testing.T) {
		l := pack.Layout{Root: t.TempDir()}
		for _, bad := range []pack.Reference{
			{Namespace: "..", Name: "api", Tag: "1.0.0-rc1"},
			{Namespace: "team", Name: "a/b", Tag: "1.0.0-rc1"},
			{Namespace: "team", Name: "api", Tag: "../1.0.0"},
			{Namespace: "team", Name: "api", Tag: "^1.0.0"},
		} {
			if err := importBytes(t, l, bad, manifest, info, tb, time.Now()); err == nil {
				t.Errorf("Import(%+v) accepted", bad)
			}
		}
		if entries, _ := os.ReadDir(l.Root); len(entries) != 0 {
			t.Errorf("a rejected import wrote %v", entries)
		}
	})

	t.Run("case-insensitive tags and immutability", func(t *testing.T) {
		l := pack.Layout{Root: t.TempDir()}
		if err := importBytes(t, l, ref, manifest, info, tb, time.Now()); err != nil {
			t.Fatal(err)
		}
		upper := mustRef(t, "reg.example/team/api:1.0.0-RC1")
		um, ui, utb := importFiles(t, upper, "one")
		if err := importBytes(t, l, upper, um, ui, utb, time.Now()); !errors.Is(err, pack.ErrVersionExists) {
			t.Fatalf("case-colliding tag: err = %v, want ErrVersionExists", err)
		}
		// Different bytes for the stored tag, and different served metadata
		// for the same tarball, are both refused.
		m2, i2, tb2 := importFiles(t, ref, "two")
		if err := importBytes(t, l, ref, m2, i2, tb2, time.Now()); !errors.Is(err, pack.ErrVersionExists) {
			t.Fatalf("different tarball: err = %v, want ErrVersionExists", err)
		}
		reformatted := append(bytes.TrimSpace(manifest), '\n', '\n')
		if err := importBytes(t, l, ref, reformatted, info, tb, time.Now()); !errors.Is(err, pack.ErrVersionExists) {
			t.Fatalf("different manifest bytes: err = %v, want ErrVersionExists", err)
		}
		if ix := readIndex(t, l, "team/api"); len(ix.Versions) != 1 {
			t.Fatalf("index = %+v", ix)
		}
	})

	t.Run("version directory is authoritative and repaired", func(t *testing.T) {
		l := pack.Layout{Root: t.TempDir()}
		if err := importBytes(t, l, ref, manifest, info, tb, time.Now()); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(l.Root, "v1/packs/team/api")
		// A crash after the rename, before index.json: the directory alone
		// still pins the version's bytes, and re-importing restores the index.
		if err := os.Remove(filepath.Join(dir, "index.json")); err != nil {
			t.Fatal(err)
		}
		m2, i2, tb2 := importFiles(t, ref, "two")
		if err := importBytes(t, l, ref, m2, i2, tb2, time.Now()); !errors.Is(err, pack.ErrVersionExists) {
			t.Fatalf("different bytes with no index entry: err = %v, want ErrVersionExists", err)
		}
		if err := importBytes(t, l, ref, manifest, info, tb, time.Now()); err != nil {
			t.Fatal(err)
		}
		if ix := readIndex(t, l, "team/api"); ix.Latest != ref.Tag {
			t.Fatalf("index not repaired: %+v", ix)
		}
		// Nothing is left behind next to the version directory (but the
		// pack's lock file, which stays).
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") && e.Name() != pack.PackLockName {
				t.Errorf("leftover temp entry %s", e.Name())
			}
		}
	})

	t.Run("concurrent with publish", func(t *testing.T) {
		l := pack.Layout{Root: t.TempDir()}
		var wg sync.WaitGroup
		tags := []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "1.5.0", "1.6.0", "1.7.0"}
		type prepared struct {
			ref                     pack.Reference
			manifest, info, tarball []byte
		}
		var all []prepared
		for _, tag := range tags {
			r := mustRef(t, "reg.example/team/api:"+tag)
			m, i, b := importFiles(t, r, tag)
			all = append(all, prepared{r, m, i, b})
		}
		for n, p := range all {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var err error
				if n%2 == 0 {
					err = importBytes(t, l, p.ref, p.manifest, p.info, p.tarball, time.Now())
				} else {
					_, err = l.Publish(p.ref, p.tarball, time.Now())
				}
				if err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if ix := readIndex(t, l, "team/api"); len(ix.Versions) != len(tags) {
			t.Fatalf("index lists %d of %d versions written concurrently: %v", len(ix.Versions), len(tags), ix.Tags())
		}
	})
}

// importBytes is Layout.ImportFile for a tarball held in memory: it is
// staged to a file first, as a mirror stages what it downloads.
func importBytes(t *testing.T, l pack.Layout, ref pack.Reference, manifest, info, tarball []byte, publishedAt time.Time) error {
	t.Helper()
	// Outside the layout, so a test can assert what an import wrote to it.
	staged := filepath.Join(t.TempDir(), "pull")
	if err := os.WriteFile(staged, tarball, 0o600); err != nil {
		t.Fatal(err)
	}
	return l.ImportFile(ref, manifest, info, staged, publishedAt)
}
