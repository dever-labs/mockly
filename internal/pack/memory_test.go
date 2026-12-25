package pack_test

import (
	"context"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// memoryBudget is the most a pack operation may allocate, in total and at
// its peak, whatever the size of the pack. The pack below is several times
// larger in both its compressed and its unpacked form, so holding either in
// memory — even once, even briefly — blows the budget.
const memoryBudget = 32 << 20

// measureMemory runs fn and fails the test if it allocated more than
// memoryBudget bytes in total, or if the heap grew by more than that at any
// sampled moment. The total is the strong assertion: it is exact (not
// sampled), does not depend on when the garbage collector runs, and any
// buffer holding the tarball or a large entry counts towards it in full.
func measureMemory(t *testing.T, what string, fn func()) {
	t.Helper()
	measureMemoryWithin(t, what, memoryBudget, fn)
}

// measureMemoryWithin is measureMemory with the budget given.
func measureMemoryWithin(t *testing.T, what string, memoryBudget uint64, fn func()) {
	t.Helper()
	measureMemoryWithinTotal(t, what, memoryBudget, memoryBudget, fn)
}

// measureMemoryWithinTotal is measureMemoryWithin with separate budgets for
// peak heap growth and for total allocation.
func measureMemoryWithinTotal(t *testing.T, what string, memoryBudget, totalBudget uint64, fn func()) {
	t.Helper()
	runtime.GC()
	var before, after, sample runtime.MemStats
	runtime.ReadMemStats(&before)

	var peak atomic.Uint64
	peak.Store(before.HeapAlloc)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				runtime.ReadMemStats(&sample)
				if sample.HeapAlloc > peak.Load() {
					peak.Store(sample.HeapAlloc)
				}
			}
		}
	}()
	start := time.Now()
	fn()
	took := time.Since(start)
	close(stop)
	<-stopped
	runtime.ReadMemStats(&after)

	total := after.TotalAlloc - before.TotalAlloc
	growth := peak.Load() - before.HeapAlloc
	t.Logf("%-44s allocated %6.2f MiB in total, peak heap growth %6.2f MiB, in %s",
		what+":", float64(total)/(1<<20), float64(growth)/(1<<20), took.Round(time.Millisecond))
	// The race runtime's instrumentation allocates on its own (Verify of the
	// many-long-names shape goes from 56 MiB to 277 MiB in total while its
	// peak heap stays at 38 MiB), so total allocation is only judged without
	// it; peak heap growth, the bound that matters, is judged in every build.
	if !raceEnabled && total > totalBudget {
		t.Errorf("%s allocated %d bytes in total, over the %d-byte budget: something is holding pack content in memory", what, total, totalBudget)
	}
	if growth > memoryBudget {
		t.Errorf("%s grew the heap by %d bytes at its peak, over the %d-byte budget", what, growth, memoryBudget)
	}
}

// TestPackOperationsUseBoundedMemory is the regression test for packs being
// validated and stored through memory: a 1 MB tarball with one 255 MiB entry
// took a registry in a 512Mi pod from 42 MB to 618 MB RSS and got it
// OOM-killed, and an honest pack of maximal size cost the same, on the
// registry and on every client installing it (times 8, in parallel).
//
// It builds a pack of the worst shape on disk — one huge highly compressible
// entry (the decompression bomb) plus tens of MiB of incompressible data (so
// the tarball itself is large) — and pushes it through every path that
// handles a whole pack: publishing from a staged file, importing into a
// mirror, a client downloading it into its cache, and a frozen
// re-verification of the cache entry.
func TestPackOperationsUseBoundedMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("handles a few hundred MiB of pack data")
	}
	zeros, random := int64(200<<20), int64(40<<20)
	if raceEnabled {
		zeros = 64 << 20 // the race detector makes hashing several times slower
	}

	// The pack source, written without holding it in memory either.
	src := t.TempDir()
	writeFile(t, filepath.Join(src, "pack.yaml"), "description: as large as a pack gets\ninclude: [fixtures/zeros.bin, fixtures/random.bin]\n")
	writeFile(t, filepath.Join(src, "mockly.yaml"), "protocols:\n  http:\n    enabled: true\n    port: 8080\n")
	if err := os.MkdirAll(filepath.Join(src, "fixtures"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(createFile(t, filepath.Join(src, "fixtures", "zeros.bin")), zeros); err != nil {
		t.Fatal(err)
	}
	rf, err := os.Create(filepath.Join(src, "fixtures", "random.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(rf, rand.New(rand.NewSource(1)), random); err != nil {
		t.Fatal(err)
	}
	if err := rf.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	upstream := pack.Layout{Root: t.TempDir()}
	srv := httptest.NewServer(http.FileServer(http.Dir(upstream.Root)))
	defer srv.Close()
	ref := mustRef(t, strings.TrimPrefix(srv.URL, "http://")+"/team/big:1.0.0")

	// Building: every source file is streamed into the tarball.
	tarball := filepath.Join(t.TempDir(), "big.tar.gz")
	var built *pack.BuildResult
	measureMemory(t, "mockly pack (Build)", func() {
		if built, err = pack.Build(src, ref, pack.BuildOptions{OutputPath: tarball}); err != nil {
			t.Fatal(err)
		}
	})
	if built.Tarball.SizeBytes <= memoryBudget || built.TotalBytes < 2*memoryBudget {
		t.Fatalf("the pack is too small to prove anything: tarball %d bytes, unpacked %d (budget %d)", built.Tarball.SizeBytes, built.TotalBytes, memoryBudget)
	}
	t.Logf("pack: %.1f MiB tarball, %.1f MiB unpacked", float64(built.Tarball.SizeBytes)/(1<<20), float64(built.TotalBytes)/(1<<20))

	// Registry: publish from a file staged under the storage directory.
	staged := stageCopy(t, upstream, tarball)
	measureMemory(t, "registry publish", func() {
		m, err := upstream.PublishFile(ref, staged, built.Tarball.SHA256, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if m.Tarball.SHA256 != built.Tarball.SHA256 {
			t.Fatalf("published digest %s, built %s", m.Tarball.SHA256, built.Tarball.SHA256)
		}
	})

	// Mirror: import what the upstream serves.
	verDir := filepath.Join(upstream.Root, "v1/packs/team/big/1.0.0")
	manifestRaw, infoRaw := []byte(mustRead(t, filepath.Join(verDir, "manifest.json"))), []byte(mustRead(t, filepath.Join(verDir, "info.json")))
	mirror := pack.Layout{Root: t.TempDir()}
	pulled := stageCopy(t, mirror, tarball)
	measureMemory(t, "mirror import", func() {
		if err := mirror.ImportFile(ref, manifestRaw, infoRaw, pulled, time.Now()); err != nil {
			t.Fatal(err)
		}
	})

	// Client: resolve, download into the cache, verify, extract.
	var installed []pack.Installed
	var lock *pack.LockFile
	measureMemory(t, "client install", func() {
		if installed, lock, err = installer(t).Install(context.Background(), specs(ref), nil, pack.InstallOptions{}); err != nil {
			t.Fatal(err)
		}
	})
	if fi, err := os.Stat(filepath.Join(installed[0].Pack.Dir, "fixtures", "zeros.bin")); err != nil || fi.Size() != zeros {
		t.Fatalf("extracted zeros.bin: %v, %v", fi, err)
	}

	// --frozen-lockfile on a warm cache: the entry is re-verified in full.
	measureMemory(t, "frozen verify of the cache", func() {
		if _, _, err := installer(t).Install(context.Background(), specs(ref), lock, pack.InstallOptions{Mode: pack.ModeFrozen}); err != nil {
			t.Fatal(err)
		}
	})

	// The store-from-a-file entry point, over an entry that has to be
	// replaced.
	if err := os.Remove(filepath.Join(installed[0].Pack.Dir, "mockly.yaml")); err != nil {
		t.Fatal(err)
	}
	measureMemory(t, "cache store from a file", func() {
		if _, err := pack.StoreCachedFile(installed[0].Entry.Integrity, tarball); err != nil {
			t.Fatal(err)
		}
	})
}

// createFile creates an empty file and returns its path.
func createFile(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// stageCopy copies the file at src into l's staging directory, as a stream.
func stageCopy(t *testing.T, l pack.Layout, src string) string {
	t.Helper()
	dir := filepath.Join(l.Root, "_staging")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close() //nolint:errcheck
	out, err := os.CreateTemp(dir, "upload-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Name()
}
