package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// privateTempDir points os.TempDir at a fresh directory for the rest of the
// test and returns it, so what `mockly publish` leaves there can be seen.
func privateTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} { // Unix; Windows
		t.Setenv(name, dir)
	}
	if got := filepath.Clean(os.TempDir()); got != filepath.Clean(dir) {
		t.Skipf("os.TempDir() = %s, not the directory set in the environment", got)
	}
	return dir
}

// publishTemps lists what publish left in dir: its own mockly-publish-*
// directory, or the build's mockly-pack-build-* one.
func publishTemps(t *testing.T, dir string) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(dir, "mockly-*"))
	if err != nil {
		t.Fatal(err)
	}
	return left
}

// countingRegistry answers every request with status and counts them.
func countingRegistry(t *testing.T, status int) (host string, requests *atomic.Int32) {
	t.Helper()
	requests = &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		io.Copy(io.Discard, r.Body) //nolint:errcheck,gosec // drain the upload
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://"), requests
}

func runPublish(ctx context.Context, args ...string) error {
	cmd := publishCmd()
	cmd.SetArgs(args)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	return cmd.ExecuteContext(ctx)
}

// TestPublishSourceDirThatFailsToBuild: a source directory that doesn't
// build is the build's error, nothing is uploaded, and the temporary
// directory the build went into is gone.
func TestPublishSourceDirThatFailsToBuild(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	host, requests := countingRegistry(t, http.StatusCreated)
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "pack.yaml"), "description: d\n")
	writeTestFile(t, filepath.Join(src, "mockly.yaml"), "protocols: [this is not a config\n")
	tmp := privateTempDir(t)

	err := runPublish(context.Background(), src, "-t", host+"/team/api:1.0.0")
	if err == nil {
		t.Fatal("a source directory that doesn't build was published")
	}
	if left := publishTemps(t, tmp); len(left) != 0 {
		t.Fatalf("a failed build left %v behind", left)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("%d request(s) made for a pack that didn't build", n)
	}
}

// TestPublishSourceDirCleansUpAfterAFailedUpload: the built tarball's
// temporary directory goes once the command is done, whatever the registry
// said.
func TestPublishSourceDirCleansUpAfterAFailedUpload(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	host, requests := countingRegistry(t, http.StatusForbidden)
	src := writePackSource(t)
	tmp := privateTempDir(t)

	err := runPublish(context.Background(), src, "-t", host+"/team/api:1.0.0")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v, want the registry's 403", err)
	}
	if n := requests.Load(); n != 1 {
		t.Fatalf("%d request(s), want the one upload", n)
	}
	if left := publishTemps(t, tmp); len(left) != 0 {
		t.Fatalf("publish left %v behind", left)
	}
}

// TestPublishInterruptedBeforeUpload: a publish cancelled before the upload
// starts (Ctrl-C during the local checks) says nothing was uploaded, sends
// nothing, and still removes its build.
func TestPublishInterruptedBeforeUpload(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	host, requests := countingRegistry(t, http.StatusCreated)
	src := writePackSource(t)
	tmp := privateTempDir(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runPublish(ctx, src, "-t", host+"/team/api:1.0.0")
	if err == nil || !strings.Contains(err.Error(), "interrupted before anything was uploaded") {
		t.Fatalf("err = %v, want an interruption before the upload", err)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("%d request(s) made after the publish was interrupted", n)
	}
	if left := publishTemps(t, tmp); len(left) != 0 {
		t.Fatalf("an interrupted publish left %v behind", left)
	}
}
