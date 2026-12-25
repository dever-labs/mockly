package pack_test

import (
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

// TestImportNeverReplacesAStoredTarball: importing a version whose directory
// already holds other tarball bytes is refused — also when the metadata
// served for it is, byte for byte, what is stored (which is the case that
// would otherwise look like "nothing to do" and leave an index and a
// manifest vouching for bytes that are not there).
func TestImportNeverReplacesAStoredTarball(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	manifest, info, tb := importFiles(t, ref, "one")
	l := pack.Layout{Root: t.TempDir()}
	if err := importBytes(t, l, ref, manifest, info, tb, time.Now()); err != nil {
		t.Fatal(err)
	}
	// The stored tarball is replaced behind the layout's back, by a valid
	// pack of the same name.
	stored := l.VersionFile(ref, ref.Tag, pack.TarballName)
	_, _, other := importFiles(t, ref, "two")
	if err := os.WriteFile(stored, other, 0o644); err != nil {
		t.Fatal(err)
	}
	err := importBytes(t, l, ref, manifest, info, tb, time.Now())
	if !errors.Is(err, pack.ErrVersionExists) {
		t.Fatalf("re-import over a stored tarball with other bytes: err = %v, want ErrVersionExists", err)
	}
	if got := mustRead(t, stored); got != string(other) {
		t.Fatal("the stored tarball was rewritten by an import")
	}
	// The same for a publish.
	if _, err := l.PublishFile(ref, stage(t, l, tb), "", time.Now()); !errors.Is(err, pack.ErrVersionExists) {
		t.Fatalf("re-publish over a stored tarball with other bytes: err = %v, want ErrVersionExists", err)
	}
}

// TestVersionDirectoriesAppearComplete: a reader that finds a version's
// directory finds all three of its files in it, at every moment of every
// publish — the directory is built under another name and renamed into
// place. (A reader is anything from the registry's read path to nginx
// serving the same tree.)
func TestVersionDirectoriesAppearComplete(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	const versions = 40
	tarballs := make([][]byte, versions)
	refs := make([]pack.Reference, versions)
	for i := range versions {
		refs[i] = mustRef(t, fmt.Sprintf("reg.example/team/api:1.%d.0", i))
		tarballs[i] = buildTarball(t, refs[i], fmt.Sprint(i))
	}
	packDir := filepath.Join(l.Root, "v1", "packs", "team", "api")

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var incomplete []string
	var looks int
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				entries, _ := os.ReadDir(packDir)
				for _, e := range entries {
					if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
						continue
					}
					for _, file := range []string{"manifest.json", "info.json", pack.TarballName} {
						fi, err := os.Stat(filepath.Join(packDir, e.Name(), file))
						if err != nil || fi.Size() == 0 {
							mu.Lock()
							incomplete = append(incomplete, e.Name()+"/"+file)
							mu.Unlock()
						}
					}
				}
				mu.Lock()
				looks++
				mu.Unlock()
			}
		}()
	}
	for i := range versions {
		if _, err := l.PublishFile(refs[i], stage(t, l, tarballs[i]), "", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	if len(incomplete) > 0 {
		t.Fatalf("readers saw version directories without all their files %d times, e.g. %s", len(incomplete), incomplete[0])
	}
	if looks < versions {
		t.Skipf("the readers only got %d looks in during %d publishes", looks, versions)
	}
	// And the index never lists a version that isn't there.
	ix := readIndex(t, l, "team/api")
	if len(ix.Versions) != versions {
		t.Fatalf("index lists %d versions, want %d", len(ix.Versions), versions)
	}
}
