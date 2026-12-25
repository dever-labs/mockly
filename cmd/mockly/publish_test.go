package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

func writePackSource(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"pack.yaml":   "description: d\n",
		"mockly.yaml": "protocols:\n  http:\n    enabled: true\n    port: 8080\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// publishTarball runs publishInput and returns the reference and the bytes
// of the tarball it selected.
func publishTarball(t *testing.T, arg, tag string) (pack.Reference, []byte, error) {
	t.Helper()
	ref, path, cleanup, err := publishInput(arg, tag, io.Discard)
	defer cleanup()
	if err != nil {
		return ref, nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return ref, data, nil
}

func TestPublishInput(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	src := writePackSource(t)
	const refStr = "reg.example/team/api:1.0.0"

	// A ref with no local build points at `mockly pack`.
	if _, _, err := publishTarball(t, refStr, ""); err == nil || !strings.Contains(err.Error(), "mockly pack") {
		t.Fatalf("unbuilt ref: %v", err)
	}
	// Ranges and fragments can't be published.
	for _, bad := range []string{"reg.example/team/api:^1.0.0", "reg.example/team/api", "reg.example/team/api:1.0.0#m"} {
		if _, _, err := publishTarball(t, bad, ""); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
	// A path needs -t; a ref must not get one.
	if _, _, err := publishTarball(t, src, ""); err == nil || !strings.Contains(err.Error(), "-t") {
		t.Fatalf("dir without -t: %v", err)
	}
	if _, _, err := publishTarball(t, refStr, refStr); err == nil {
		t.Fatal("-t with a ref argument accepted")
	}

	// A source dir builds inline, without touching the build store.
	ref, data, err := publishTarball(t, src, refStr)
	if err != nil || ref.String() != refStr || len(data) == 0 {
		t.Fatalf("dir: %v %d %v", ref, len(data), err)
	}
	if _, err := pack.InspectArchive(bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	storePath, _ := pack.BuildStorePath(ref)
	if _, err := os.Stat(storePath); !os.IsNotExist(err) {
		t.Fatalf("inline publish wrote to the build store: %v", err)
	}

	// After `mockly pack`, the bare ref finds the build; a tarball path works with -t.
	if _, err := pack.Build(src, ref, pack.BuildOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, data2, err := publishTarball(t, refStr, ""); err != nil || len(data2) == 0 {
		t.Fatalf("built ref: %v", err)
	}
	if _, data3, err := publishTarball(t, storePath, refStr); err != nil || len(data3) == 0 {
		t.Fatalf("tarball path: %v", err)
	}
}

// TestPublishMissingFileSaysSo is the regression test for
// `mockly publish ./dist/pack.tar.gz` with no such file being parsed as a
// pack reference and answered with "must pin an exact version".
func TestPublishMissingFileSaysSo(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	missing := filepath.Join(t.TempDir(), "nope")
	for _, arg := range []string{"./dist/pack.tar.gz", "../pack.tgz", "pack.tar.gz", "dist/pack.tgz", missing, "./pack-source"} {
		for _, tag := range []string{"", "reg.example/team/api:1.0.0"} {
			_, _, _, err := publishInput(arg, tag, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "no such file") || !strings.Contains(err.Error(), arg) {
				t.Errorf("publish %s (-t %q): err = %v, want \"%s: no such file or directory\"", arg, tag, err, arg)
			}
		}
	}
	// Something that can only be a reference is still treated as one.
	if _, _, _, err := publishInput("reg.example/team/api", "", io.Discard); err == nil || !strings.Contains(err.Error(), "exact version") {
		t.Errorf("unpinned ref: err = %v", err)
	}
}

// TestPublishValidatesTheTarballLocally is the regression test for
// `publish <file> -t` uploading whatever the file held: it is now checked
// (size, pack validity, built-for reference) before any request is made.
func TestPublishValidatesTheTarballLocally(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	refStr := host + "/team/api:1.0.0"
	dir := t.TempDir()

	garbage := filepath.Join(dir, "garbage.tar.gz")
	writeTestFile(t, garbage, "not a tarball")
	huge := filepath.Join(dir, "huge.tar.gz")
	f, err := os.Create(huge)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(pack.MaxTarballBytes + 1); err != nil { // sparse
		t.Fatal(err)
	}
	f.Close() //nolint:errcheck,gosec
	otherRef, err := pack.ParseReference(host + "/team/other:1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	other, err := pack.Build(writePackSource(t), otherRef, pack.BuildOptions{OutputPath: filepath.Join(dir, "other.tar.gz")})
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct{ path, want string }{
		"not a pack":        {garbage, "not a valid pack"},
		"over the limit":    {huge, "limit"},
		"built for another": {other.TarballPath, "built as team/other:1.0.0"},
	} {
		cmd := publishCmd()
		cmd.SetArgs([]string{tc.path, "-t", refStr})
		cmd.SetOut(io.Discard)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one containing %q", name, err, tc.want)
		}
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("%d request(s) were made for tarballs that fail the local check", n)
	}
}

// TestPublishArgumentIsARefUnlessWrittenAsAPath is the regression test for
// `mockly publish acme/p` changing its meaning with the directory it is run
// in: with a directory acme/p there, the argument was a path.
func TestPublishArgumentIsARefUnlessWrittenAsAPath(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	t.Chdir(t.TempDir())
	// A pack source at ./team/api, which is also how a pack is named.
	if err := os.MkdirAll(filepath.Join("team", "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"pack.yaml": "description: d\n", "mockly.yaml": "protocols:\n  http:\n    enabled: true\n    port: 8080\n"} {
		writeTestFile(t, filepath.Join("team", "api", name), body)
	}
	const refStr = "reg.example/team/api:1.0.0"

	// Bare, it is the reference team/api — with or without the directory.
	_, _, err := publishTarball(t, "team/api", "")
	if err == nil || !strings.Contains(err.Error(), "exact version") {
		t.Fatalf("publish team/api: err = %v, want it read as a reference (which needs an exact version)", err)
	}
	_, _, err = publishTarball(t, "team/api:1.0.0", "")
	if err == nil || !strings.Contains(err.Error(), "no local build") {
		t.Fatalf("publish team/api:1.0.0: err = %v, want it read as a reference with no local build", err)
	}
	// ...and with -t the two readings are pointed out instead of one being
	// picked.
	_, _, err = publishTarball(t, "team/api", refStr)
	if err == nil || !strings.Contains(err.Error(), "./team/api") || !strings.Contains(err.Error(), "reads as a pack reference") {
		t.Fatalf("publish team/api -t: err = %v, want it to say how to name the directory", err)
	}
	// Written as a path, it is the directory.
	for _, arg := range []string{"./team/api", "." + string(filepath.Separator) + filepath.Join("team", "api"), mustAbs(t, filepath.Join("team", "api"))} {
		ref, data, err := publishTarball(t, arg, refStr)
		if err != nil || ref.String() != refStr || len(data) == 0 {
			t.Fatalf("publish %s -t: %v, %d bytes, %v", arg, ref, len(data), err)
		}
	}
	// A reference with no local build mentions the directory of the same
	// name, in case that is what was meant.
	if _, err := pack.ParseReference("team/api:1.0.0"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join("team", "api:1.0.0"), 0o755); err == nil {
		_, _, err = publishTarball(t, "team/api:1.0.0", "")
		if err == nil || !strings.Contains(err.Error(), "no local build") || !strings.Contains(err.Error(), "write it as a path") {
			t.Fatalf("publish of a ref that is also a directory: err = %v", err)
		}
	}
	// Things that can't be a reference are still paths without ceremony.
	writeTestFile(t, "pack.tar.gz", "x")
	if err := os.Mkdir("payments-api", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{"pack.tar.gz", "payments-api"} {
		_, _, err := publishTarball(t, arg, "")
		if err == nil || !strings.Contains(err.Error(), "needs -t") {
			t.Errorf("publish %s: err = %v, want it read as a path (which needs -t)", arg, err)
		}
	}
	// The help says so.
	if !strings.Contains(publishCmd().Long, "./payments/api, not payments/api") {
		t.Error("the publish help doesn't explain how to name a path that reads like a reference")
	}
}

func mustAbs(t *testing.T, p string) string {
	t.Helper()
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// handMadePack writes a structurally valid pack.tar.gz with the given
// manifest.json, info.json and mockly.yaml — what a tool other than `mockly
// pack` could produce.
func handMadePack(t *testing.T, manifestJSON, infoJSON, mocklyYAML string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hand-made.tar.gz")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	sum := sha256.Sum256([]byte(mocklyYAML))
	for _, e := range [][2]string{
		{"manifest.json", manifestJSON},
		{"info.json", infoJSON},
		{"CHECKSUMS.sha256", hex.EncodeToString(sum[:]) + "  mockly.yaml\n"},
		{"mockly.yaml", mocklyYAML},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: e[0], Mode: 0o644, Size: int64(len(e[1])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e[1])); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []io.Closer{tw, gz, f} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

// TestPublishChecksLocallyWhatTheRegistryChecks is the regression test for
// the local validation being weaker than the registry's: a tarball whose
// info.json named another pack, or whose metadata was larger than clients
// read, was uploaded in full (up to 64 MiB) before the registry refused it.
// And a pack that consumers can't load is not sent at all.
func TestPublishChecksLocallyWhatTheRegistryChecks(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	refStr := host + "/team/api:1.0.0"
	const (
		okManifest = `{"schema_version":1,"name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{"http":[{"port":8080}]}}`
		okInfo     = `{"schema_version":1,"name":"team/api","tag":"1.0.0"}`
		okConfig   = "protocols:\n  http:\n    enabled: true\n    port: 8080\n"
	)
	for name, tc := range map[string]struct{ path, want string }{
		"info.json names another pack": {
			handMadePack(t, okManifest, `{"schema_version":1,"name":"team/other","tag":"1.0.0"}`, okConfig), "info.json names team/other:1.0.0"},
		"info.json larger than clients read": {
			handMadePack(t, okManifest, `{"schema_version":1,"name":"team/api","tag":"1.0.0","description":"`+strings.Repeat("d", 4<<20)+`"}`, okConfig), "limit"},
		"a config consumers can't load": {
			handMadePack(t, okManifest, okInfo, "protocols:\n  http:\n    enabled: true\n    port: ${PORT_FROM_MY_SHELL}\n"), "would fail to load for consumers"},
		"a footprint that isn't the config's": {
			handMadePack(t, strings.Replace(okManifest, "8080", "9999", 1), okInfo, okConfig), "would fail to load for consumers"},
	} {
		cmd := publishCmd()
		cmd.SetArgs([]string{tc.path, "-t", refStr})
		cmd.SetOut(io.Discard)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one containing %q", name, err, tc.want)
		}
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("%d request(s) were made for tarballs the registry (or a consumer) would refuse", n)
	}
	// The control: the same hand-made pack, consistent, is sent.
	cmd := publishCmd()
	cmd.SetArgs([]string{handMadePack(t, okManifest, okInfo, okConfig), "-t", refStr})
	cmd.SetOut(io.Discard)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if err := cmd.Execute(); err == nil || requests.Load() != 1 {
		t.Fatalf("a consistent hand-made pack: err = %v, %d request(s); want it uploaded (to a server that answers 500)", err, requests.Load())
	}
}
