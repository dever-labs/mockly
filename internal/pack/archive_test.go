package pack_test

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

const sampleEntrypoint = `
mockly:
  ui:
    port: 9090
  api:
    port: 9091
protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: hello
        request:
          method: GET
          path: /hello
        response:
          status: 200
          body: "hi"
`

// sampleSource writes a complete pack source dir and returns its path.
func sampleSource(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("pack.yaml", `
description: Sample pack
license: MIT
tags: [sample]
include:
  - fixtures/**
`)
	write("mockly.yaml", sampleEntrypoint)
	write("fixtures/a.json", `{"a":1}`)
	write("fixtures/nested/b.json", `{"b":2}`)
	write("scratch.txt", "not included") // must NOT be packed
	return dir
}

func readTarball(t *testing.T, path string) map[string][]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	out := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[hdr.Name] = data
	}
	return out
}

func TestBuildProducesTarball(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	dir := sampleSource(t)
	ref, err := pack.ParseReference("h.io/team/sample:1.0.0")
	if err != nil {
		t.Fatal(err)
	}

	res, err := pack.Build(dir, ref, pack.BuildOptions{})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// Tarball written to the ref-keyed build store.
	wantPath, _ := pack.BuildStorePath(ref)
	if res.TarballPath != wantPath {
		t.Errorf("TarballPath = %q, want %q", res.TarballPath, wantPath)
	}
	if res.Tarball == nil || res.Tarball.SHA256 == "" || res.Tarball.SizeBytes == 0 {
		t.Fatalf("missing tarball info: %+v", res.Tarball)
	}

	entries := readTarball(t, res.TarballPath)
	for _, want := range []string{"manifest.json", "info.json", "mockly.yaml", "fixtures/a.json", "fixtures/nested/b.json", "CHECKSUMS.sha256"} {
		if _, ok := entries[want]; !ok {
			t.Errorf("tarball missing %q (entries: %v)", want, keys(entries))
		}
	}
	if _, ok := entries["scratch.txt"]; ok {
		t.Error("scratch.txt must not be packed (not in include allow-list)")
	}

	// Bundled manifest carries footprint but no tarball digest (circular).
	var m pack.Manifest
	if err := json.Unmarshal(entries["manifest.json"], &m); err != nil {
		t.Fatal(err)
	}
	if m.Name != "team/sample" || m.Tag != "1.0.0" || m.Tarball != nil {
		t.Errorf("bundled manifest unexpected: %+v", m)
	}
	if len(m.Footprint["http"]) != 1 || m.Footprint["http"][0].Port != 8080 {
		t.Errorf("manifest footprint = %+v", m.Footprint)
	}

	// Recorded tarball sha256 must match the actual file bytes.
	got := fileSHA256(t, res.TarballPath)
	if got != res.Tarball.SHA256 {
		t.Errorf("recorded sha256 %s != actual %s", res.Tarball.SHA256, got)
	}
}

func TestBuildReproducible(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	dir := sampleSource(t)
	ref, _ := pack.ParseReference("h.io/team/sample:1.0.0")

	out1 := filepath.Join(t.TempDir(), "a.tar.gz")
	out2 := filepath.Join(t.TempDir(), "b.tar.gz")
	r1, err := pack.Build(dir, ref, pack.BuildOptions{OutputPath: out1})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := pack.Build(dir, ref, pack.BuildOptions{OutputPath: out2})
	if err != nil {
		t.Fatal(err)
	}
	if r1.Tarball.SHA256 != r2.Tarball.SHA256 {
		t.Errorf("non-reproducible build: %s != %s", r1.Tarball.SHA256, r2.Tarball.SHA256)
	}
}

func TestBuildDryRun(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	dir := sampleSource(t)
	ref, _ := pack.ParseReference("h.io/team/sample:1.0.0")

	res, err := pack.Build(dir, ref, pack.BuildOptions{DryRun: true})
	if err != nil {
		t.Fatalf("Build dry-run: %v", err)
	}
	if res.TarballPath != "" || res.Tarball != nil {
		t.Errorf("dry-run must not write a tarball: %+v", res)
	}
	wantFiles := []string{"fixtures/a.json", "fixtures/nested/b.json", "mockly.yaml"}
	got := append([]string(nil), res.Files...)
	sort.Strings(got)
	if len(got) != len(wantFiles) {
		t.Fatalf("dry-run files = %v, want %v", got, wantFiles)
	}
	for i := range wantFiles {
		if got[i] != wantFiles[i] {
			t.Errorf("dry-run files = %v, want %v", got, wantFiles)
			break
		}
	}
	// No file was written to the build store.
	storePath, _ := pack.BuildStorePath(ref)
	if _, err := os.Stat(storePath); !os.IsNotExist(err) {
		t.Errorf("dry-run wrote to build store at %q", storePath)
	}
}

func TestBuildDeadGlobFails(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pack.yaml"), []byte("include:\n  - nope/**\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "mockly.yaml"), []byte(sampleEntrypoint), 0o644); err != nil {
		t.Fatal(err)
	}
	ref, _ := pack.ParseReference("h.io/team/sample:1.0.0")
	if _, err := pack.Build(dir, ref, pack.BuildOptions{DryRun: true}); err == nil {
		t.Fatal("expected dead-glob error for include that matches nothing")
	}
}

func TestBuildMissingEntrypointFails(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pack.yaml"), []byte("entrypoint: missing.yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ref, _ := pack.ParseReference("h.io/team/sample:1.0.0")
	if _, err := pack.Build(dir, ref, pack.BuildOptions{DryRun: true}); err == nil {
		t.Fatal("expected error for missing entrypoint")
	}
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func fileSHA256(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestBuildRejectsDotDotFileNames(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	dir := t.TempDir()
	for name, content := range map[string]string{
		"pack.yaml":          "include:\n  - fixtures/**\n",
		"mockly.yaml":        sampleEntrypoint,
		"fixtures/a..b.json": "{}",
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ref, _ := pack.ParseReference("h.io/team/sample:1.0.0")
	if _, err := pack.Build(dir, ref, pack.BuildOptions{DryRun: true}); err == nil {
		t.Fatal("expected Build to refuse a file name containing \"..\"")
	}
}

// TestBuildRejectsOversizedMetadata: the author must find out at build time
// that the pack's manifest.json would be too large for any client to fetch,
// not after a registry has accepted (and made immutable) an unusable version.
func TestBuildRejectsOversizedMetadata(t *testing.T) {
	dir := t.TempDir()
	var cfg strings.Builder
	cfg.WriteString("protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n")
	for i := 0; i < 6000; i++ {
		fmt.Fprintf(&cfg, "      - id: m%d\n        request: {method: GET, path: /api/v1/some/fairly/long/resource/path/%05d}\n        response: {status: 200}\n", i, i)
	}
	writeFile(t, filepath.Join(dir, "pack.yaml"), "description: big\n")
	writeFile(t, filepath.Join(dir, "mockly.yaml"), cfg.String())
	ref, _ := pack.ParseReference("h.io/team/big:1.0.0")

	for name, opts := range map[string]pack.BuildOptions{
		"build":   {OutputPath: filepath.Join(dir, "out.tar.gz")},
		"dry run": {DryRun: true},
	} {
		_, err := pack.Build(dir, ref, opts)
		if !errors.Is(err, pack.ErrInvalidPack) || !strings.Contains(err.Error(), "manifest.json") {
			t.Errorf("%s: err = %v, want ErrInvalidPack about manifest.json", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "out.tar.gz")); !os.IsNotExist(err) {
		t.Error("a rejected build wrote a tarball")
	}
}

// TestBuildAppliesReaderNameRules: every name the reader refuses is refused
// when packing, by name, so an author never builds a pack that can't be
// published or installed.
func TestBuildAppliesReaderNameRules(t *testing.T) {
	ref, _ := pack.ParseReference("h.io/team/sample:1.0.0")
	for name, tc := range map[string]struct {
		files []string
		want  string
	}{
		"case-fold duplicate":  {[]string{"fixtures/A.txt", "fixtures/a.txt"}, "differ only in letter case"},
		"reserved device name": {[]string{"fixtures/nul.txt"}, "reserved device name"},
		"colon":                {[]string{"fixtures/a:b.txt"}, "file names in a pack may only use the ASCII letters and digits and . _ - + = , @"},
		"space":                {[]string{"fixtures/get user.json"}, "it contains ' ' (U+0020)"},
		"non-ASCII":            {[]string{"fixtures/caf\xc3\xa9.json"}, "U+00E9"},
		"metadata name":        {[]string{"manifest.json"}, "reserved for the pack's own metadata"},
		"metadata case":        {[]string{"Info.JSON"}, "info.json only in letter case"},
		"segment too long":     {[]string{"fixtures/" + strings.Repeat("x", 129)}, "over the 128-byte limit"},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "colon" && runtime.GOOS == "windows" {
				// NTFS reads "a:b.txt" as the stream "b.txt" of a file "a",
				// so the fixture is a file named "a", which is a fine name.
				// No Windows source tree can hold a ':' name; the rule is
				// covered without the filesystem by TestInspectArchiveNameHygiene.
				t.Skip("SKIPPED: Windows can't create a file name containing ':'")
			}
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "pack.yaml"), "include:\n  - \"**\"\n")
			writeFile(t, filepath.Join(dir, "mockly.yaml"), sampleEntrypoint)
			for _, f := range tc.files {
				writeFile(t, filepath.Join(dir, f), "x")
			}
			if entries, _ := os.ReadDir(filepath.Join(dir, filepath.Dir(tc.files[0]))); name == "case-fold duplicate" && len(entries) < 2 {
				t.Skip("SKIPPED: the two fixture files differ only in letter case and this filesystem made them one file; the same rule is covered without the filesystem by TestInspectArchiveNameHygiene")
			}
			for mode, opts := range map[string]pack.BuildOptions{
				"build":   {OutputPath: filepath.Join(t.TempDir(), "out.tar.gz")},
				"dry run": {DryRun: true},
			} {
				_, err := pack.Build(dir, ref, opts)
				if err == nil || !strings.Contains(err.Error(), "cannot bundle") || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s: err = %v, want \"cannot bundle ...\" mentioning %q", mode, err, tc.want)
				}
			}
		})
	}
}

// TestBuildOutputPassesInspection: what Build writes is what InspectArchive
// accepts, with the digest Build reported.
func TestBuildOutputPassesInspection(t *testing.T) {
	ref, _ := pack.ParseReference("h.io/team/sample:1.0.0")
	res, err := pack.Build(sampleSource(t), ref, pack.BuildOptions{OutputPath: filepath.Join(t.TempDir(), "out.tar.gz")})
	if err != nil {
		t.Fatal(err)
	}
	info, err := pack.InspectArchiveFile(res.TarballPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Tarball != *res.Tarball || len(info.Files) != len(res.Files) {
		t.Fatalf("inspected %+v (%d files), built %+v (%d files)", info.Tarball, len(info.Files), res.Tarball, len(res.Files))
	}
}

// TestBuildChecksumsAreSortedByPath is the regression test for
// CHECKSUMS.sha256 being sorted by its whole lines — by digest, that is —
// while it is documented (and read by people) as sorted by path.
func TestBuildChecksumsAreSortedByPath(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	dir := sampleSource(t)
	// Contents whose digests sort the other way round from their paths.
	b := mustRead(t, filepath.Join(dir, "fixtures/nested/b.json"))
	bSum := sha256.Sum256([]byte(b))
	for i := 0; ; i++ {
		a := fmt.Sprintf(`{"a":%d}`, i)
		if aSum := sha256.Sum256([]byte(a)); hex.EncodeToString(aSum[:]) > hex.EncodeToString(bSum[:]) {
			writeFile(t, filepath.Join(dir, "fixtures/a.json"), a)
			break
		}
	}
	ref, err := pack.ParseReference("h.io/team/sample:1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	res, err := pack.Build(dir, ref, pack.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(readTarball(t, res.TarballPath)["CHECKSUMS.sha256"]), "\n"), "\n")
	var paths, digests []string
	for _, line := range lines {
		sum, p, ok := strings.Cut(line, "  ")
		if !ok {
			t.Fatalf("malformed line %q", line)
		}
		digests, paths = append(digests, sum), append(paths, p)
	}
	if want := []string{"fixtures/a.json", "fixtures/nested/b.json", "mockly.yaml"}; strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("CHECKSUMS.sha256 lists %v, want %v (sorted by path)", paths, want)
	}
	if sort.StringsAreSorted(digests) {
		t.Fatal("fixture: the digests are in path order too, so this proves nothing")
	}
}
