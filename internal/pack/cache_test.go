package pack_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// cacheFixture returns a valid tarball, its integrity string and the cache
// directory it belongs in, under a fresh MOCKLY_CACHE_DIR.
func cacheFixture(t *testing.T) (tarball []byte, integrity, dir string) {
	t.Helper()
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	tarball = buildTarball(t, mustRef(t, "reg.example/team/api:1.0.0"), "one")
	integrity = pack.DigestBytes(tarball)
	dir, err := pack.PackCacheDir(strings.TrimPrefix(integrity, "sha256-"))
	if err != nil {
		t.Fatal(err)
	}
	return tarball, integrity, dir
}

func TestStoreCachedRoundTrip(t *testing.T) {
	tarball, integrity, dir := cacheFixture(t)
	if got, err := pack.LoadCached(integrity); err != nil || got != nil {
		t.Fatalf("empty cache: LoadCached = %v, %v", got, err)
	}
	stored, err := pack.StoreCached(integrity, tarball)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Dir != dir || !strings.Contains(entrypointBody(t, stored), "one") {
		t.Fatalf("stored = %+v", stored)
	}
	loaded, err := pack.LoadCached(integrity)
	if err != nil || loaded == nil || loaded.Manifest.Name != "team/api" {
		t.Fatalf("LoadCached = %+v, %v", loaded, err)
	}
	// Nothing temporary is left beside it.
	entries, _ := os.ReadDir(filepath.Dir(dir))
	if len(entries) != 1 {
		t.Fatalf("cache has %d entries, want just the pack", len(entries))
	}
}

// TestStoreCachedReplacesUnusableEntry is the regression test for a cache
// directory that exists but isn't a complete pack: it used to read as "not
// cached" while making every attempt to store the pack fail on the rename.
func TestStoreCachedReplacesUnusableEntry(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, dir string){
		"directory without manifest.json": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "mockly.yaml"), "half extracted")
		},
		"corrupt manifest.json": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "manifest.json"), "{not json")
		},
	} {
		t.Run(name, func(t *testing.T) {
			tarball, integrity, dir := cacheFixture(t)
			damage(t, dir)
			if got, err := pack.LoadCached(integrity); err != nil || got != nil {
				t.Fatalf("damaged entry: LoadCached = %v, %v, want not cached", got, err)
			}
			stored, err := pack.StoreCached(integrity, tarball)
			if err != nil {
				t.Fatalf("StoreCached over a damaged entry: %v", err)
			}
			if !strings.Contains(entrypointBody(t, stored), "one") {
				t.Fatal("entry was not replaced with the pack's content")
			}
			if got, err := pack.LoadCached(integrity); err != nil || got == nil {
				t.Fatalf("after repair: LoadCached = %v, %v", got, err)
			}
		})
	}
}

func TestStoreCachedRemovesStaleTempDirs(t *testing.T) {
	tarball, integrity, dir := cacheFixture(t)
	root := filepath.Dir(dir)
	stale := filepath.Join(root, ".deadbeef.tmp-123")
	fresh := filepath.Join(root, ".cafef00d.tmp-456")
	other := filepath.Join(root, "not-a-temp")
	for _, d := range []string{stale, fresh, other} {
		writeFile(t, filepath.Join(d, "f"), "x")
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, d := range []string{stale, other} {
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := pack.StoreCached(integrity, tarball); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale temp dir still there (stat err = %v)", err)
	}
	for _, d := range []string{fresh, other} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s should have been left alone: %v", filepath.Base(d), err)
		}
	}
}

// TestCachedPackVerify: Verify is what --frozen-lockfile relies on to not
// take a cached pack on trust.
func TestCachedPackVerify(t *testing.T) {
	for name, tc := range map[string]struct {
		damage func(t *testing.T, dir string)
		want   string
	}{
		"intact": {func(*testing.T, string) {}, ""},
		"edited file": {func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "mockly.yaml"), "protocols: {}\n")
		}, "checksum mismatch"},
		"added file": {func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "extra.yaml"), "protocols: {}\n")
		}, "extra.yaml"},
		"removed file": {func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "mockly.yaml")); err != nil {
				t.Fatal(err)
			}
		}, "mockly.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			tarball, integrity, dir := cacheFixture(t)
			stored, err := pack.StoreCached(integrity, tarball)
			if err != nil {
				t.Fatal(err)
			}
			tc.damage(t, dir)
			err = stored.Verify()
			if tc.want == "" && err != nil {
				t.Fatalf("Verify of an intact pack: %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("Verify = %v, want an error mentioning %q", err, tc.want)
			}
		})
	}
}

// TestLoadCachedNeedsChecksums: an entry that can't be re-verified (stored
// before the cache kept CHECKSUMS.sha256) is fetched again, not trusted.
func TestLoadCachedNeedsChecksums(t *testing.T) {
	tarball, integrity, dir := cacheFixture(t)
	if _, err := pack.StoreCached(integrity, tarball); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "CHECKSUMS.sha256")); err != nil {
		t.Fatal(err)
	}
	if got, err := pack.LoadCached(integrity); err != nil || got != nil {
		t.Fatalf("LoadCached = %v, %v, want not cached", got, err)
	}
	stored, err := pack.StoreCached(integrity, tarball)
	if err != nil {
		t.Fatal(err)
	}
	if err := stored.Verify(); err != nil {
		t.Fatalf("after re-storing: %v", err)
	}
}
