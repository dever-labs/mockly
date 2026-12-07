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
		if err := dst.Import(tc.ref, tc.manifest, tc.info, tc.tarball, published); err == nil {
			t.Errorf("%s: import accepted", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dst.Root, "v1")); !os.IsNotExist(err) {
		t.Fatalf("rejected imports wrote files: %v", err)
	}

	if err := dst.Import(ref, manifest, info, tb, published); err != nil {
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
	if err := dst.Import(ref, manifest, info, tb, published); err != nil {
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
