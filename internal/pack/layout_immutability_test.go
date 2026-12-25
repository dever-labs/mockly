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

// TestImportNeverReplacesAStoredTarball: importing or publishing a version
// whose directory holds other tarball bytes is refused — unless the stored
// tarball is the damaged one (the index records other bytes as published)
// and the bytes offered are exactly the published ones: those put the
// version back. Neither the damaged bytes (which the stored manifest and
// index don't vouch for) nor any third tarball gets in.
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
	otherManifest, otherInfo, other := importFiles(t, ref, "two")
	if err := os.WriteFile(stored, other, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, third := importFiles(t, ref, "three")
	for name, try := range map[string]func() error{
		"import of a third tarball": func() error {
			m, i, _ := importFiles(t, ref, "three")
			return importBytes(t, l, ref, m, i, third, time.Now())
		},
		"publish of a third tarball": func() error {
			_, err := l.PublishFile(ref, stage(t, l, third), "", time.Now())
			return err
		},
		"import of the damaged bytes": func() error {
			return importBytes(t, l, ref, otherManifest, otherInfo, other, time.Now())
		},
		"publish of the damaged bytes": func() error {
			_, err := l.PublishFile(ref, stage(t, l, other), "", time.Now())
			return err
		},
	} {
		if err := try(); !errors.Is(err, pack.ErrVersionExists) {
			t.Fatalf("%s over a damaged version: err = %v, want ErrVersionExists", name, err)
		}
		if got := mustRead(t, stored); got != string(other) {
			t.Fatalf("%s rewrote the stored tarball", name)
		}
	}
	manifestBefore := mustRead(t, l.VersionFile(ref, ref.Tag, "manifest.json"))
	indexBefore := mustRead(t, l.VersionFile(ref, "", ""))

	// The published bytes repair it, by import and by publish alike.
	if err := importBytes(t, l, ref, manifest, info, tb, time.Now()); err != nil {
		t.Fatalf("re-import of the published bytes over a damaged version: %v", err)
	}
	if got := mustRead(t, stored); got != string(tb) {
		t.Fatal("re-importing the published bytes did not restore the tarball")
	}
	if err := os.WriteFile(stored, other, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := l.PublishFile(ref, stage(t, l, tb), "", time.Now()); err != nil {
		t.Fatalf("re-publish of the published bytes over a damaged version: %v", err)
	}
	if got := mustRead(t, stored); got != string(tb) {
		t.Fatal("re-publishing the published bytes did not restore the tarball")
	}
	// What clients pinned is untouched.
	if mustRead(t, l.VersionFile(ref, ref.Tag, "manifest.json")) != manifestBefore || mustRead(t, l.VersionFile(ref, "", "")) != indexBefore {
		t.Fatal("the repair changed the served manifest.json or index.json")
	}
	report, err := l.Reconcile(ref.Namespace, ref.Name)
	if err != nil || len(report.Damaged) != 0 {
		t.Fatalf("after the repair: reconcile = %+v, %v; want nothing damaged", report, err)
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
