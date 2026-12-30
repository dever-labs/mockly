package registry_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/registry"
)

// upstreamWithPack is an upstream registry holding team/api:1.0.0, fronted
// by a recorder.
func upstreamWithPack(t *testing.T) *recordingUpstream {
	t.Helper()
	up := newServer(t, nil)
	ref := up.ref("team/api:1.0.0")
	if _, _, err := up.client(adminToken).Publish(context.Background(), ref, buildPack(t, ref, "v1", "d")); err != nil {
		t.Fatal(err)
	}
	return recordUpstream(t, up)
}

// assertNothingMirrored checks that a refused pull left nothing behind: no
// version, no staged download, and no bytes counted as stored.
func assertNothingMirrored(t *testing.T, mirror *testServer) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(mirror.storage, "v1", "packs", "team", "api", "1.0.0")); !os.IsNotExist(err) {
		t.Errorf("a pull the mirror refused was stored: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(mirror.storage, "_staging")); len(entries) != 0 {
		t.Errorf("a refused pull left files in staging: %v", entries)
	}
	if got := gauge(t, mirror, "mockly_registry_stored_bytes"); got != 0 {
		t.Errorf("mockly_registry_stored_bytes = %v after a refused pull, want 0", got)
	}
}

// getVersionFile fetches the mirrored tarball and returns the status and
// the API's error message.
func getVersionFile(t *testing.T, mirror *testServer) (int, string) {
	t.Helper()
	resp, body := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", "")
	if resp.StatusCode == http.StatusOK {
		return resp.StatusCode, ""
	}
	return resp.StatusCode, errorBody(t, resp, body)
}

// TestMirrorRefusesPullsItCannotStore: a pull-through that the mirror's
// storage can't take is answered 507 and leaves nothing behind — whether it
// is over a quota (found out once the tarball is downloaded and its size is
// known) or the volume is low on space or unwritable (found out before
// anything is downloaded).
func TestMirrorRefusesPullsItCannotStore(t *testing.T) {
	const want = "can't store this version right now"

	t.Run("over max_namespace_bytes", func(t *testing.T) {
		rec := upstreamWithPack(t)
		mirror := mirrorOf(t, rec.ts.URL, func(c *registry.Config) { c.MaxNamespaceBytes = 16 })
		for attempt := range 2 {
			status, msg := getVersionFile(t, mirror)
			if status != http.StatusInsufficientStorage || !strings.Contains(msg, want) {
				t.Fatalf("attempt %d: pulling a pack over the namespace quota: %d %q, want 507 saying %q", attempt, status, msg, want)
			}
		}
		if got := rec.count("/pack.tar.gz"); got != 2 {
			t.Errorf("upstream tarball requested %d times, want 2 (the quota is only known to be exceeded once the size is)", got)
		}
		assertNothingMirrored(t, mirror)
		_, metrics := mirror.get("/metrics", "")
		if got := metricValue(string(metrics), `mockly_registry_mirror_pulls_total{result="error"}`); got != 2 {
			t.Errorf(`mirror_pulls_total{result="error"} = %v, want 2`, got)
		}
		// A namespace with no quota problem is unaffected.
		if resp, _ := mirror.get("/v1/packs/team/api/index.json", ""); resp.StatusCode != http.StatusOK {
			t.Errorf("the index of a pack whose version couldn't be stored: %s, want 200", resp.Status)
		}
	})

	t.Run("below min_free_bytes", func(t *testing.T) {
		// The upstream is seeded first: the disk-space hook is process-wide.
		rec := upstreamWithPack(t)
		defer registry.SetReadyCacheFor(0)()
		defer registry.SetDiskSpace(func(string) (uint64, uint64, bool) { return 1 << 20, 1 << 30, true })()
		mirror := mirrorOf(t, rec.ts.URL, func(c *registry.Config) { c.MinFreeBytes = 100 << 20 })
		status, msg := getVersionFile(t, mirror)
		if status != http.StatusInsufficientStorage || !strings.Contains(msg, want) {
			t.Fatalf("pulling with the volume below min_free_bytes: %d %q, want 507 saying %q", status, msg, want)
		}
		if got := rec.count("/pack.tar.gz"); got != 0 {
			t.Errorf("upstream tarball requested %d times with no room to store it, want 0", got)
		}
		assertNothingMirrored(t, mirror)
	})

	t.Run("unwritable storage", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("directory permissions don't make storage read-only on Windows")
		}
		skipIfRoot(t)
		defer registry.SetReadyCacheFor(0)()
		rec := upstreamWithPack(t)
		mirror := mirrorOf(t, rec.ts.URL, nil)
		if err := os.Chmod(mirror.storage, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(mirror.storage, 0o755) }) //nolint:gosec // a test directory
		status, msg := getVersionFile(t, mirror)
		if status != http.StatusInsufficientStorage || !strings.Contains(msg, want) {
			t.Fatalf("pulling onto unwritable storage: %d %q, want 507 saying %q", status, msg, want)
		}
		if got := rec.count("/pack.tar.gz"); got != 0 {
			t.Errorf("upstream tarball requested %d times with storage unwritable, want 0", got)
		}
		if _, err := os.Stat(filepath.Join(mirror.storage, "v1", "packs", "team", "api", "1.0.0")); !os.IsNotExist(err) {
			t.Errorf("a pull onto unwritable storage was stored: %v", err)
		}
	})
}
