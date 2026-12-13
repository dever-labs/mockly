package pack_test

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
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
