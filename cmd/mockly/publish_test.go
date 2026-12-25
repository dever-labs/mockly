package main

import (
	"bytes"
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
	ref, path, cleanup, err := publishInput(arg, tag)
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
			_, _, _, err := publishInput(arg, tag)
			if err == nil || !strings.Contains(err.Error(), "no such file") || !strings.Contains(err.Error(), arg) {
				t.Errorf("publish %s (-t %q): err = %v, want \"%s: no such file or directory\"", arg, tag, err, arg)
			}
		}
	}
	// Something that can only be a reference is still treated as one.
	if _, _, _, err := publishInput("reg.example/team/api", ""); err == nil || !strings.Contains(err.Error(), "exact version") {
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
