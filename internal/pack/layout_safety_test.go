package pack_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// storedDigest is the sha256 of the tarball stored for team/<name>:1.0.0.
func storedDigest(t *testing.T, l pack.Layout, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(l.Root, "v1/packs/team", name, "1.0.0", "pack.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	return hexDigest(data)
}

// checkOneWinner asserts what immutability means when several writers
// publish different bytes for one tag at once: exactly one succeeds, the
// others get ErrVersionExists, and the directory, its manifest and the
// index all hold the winner's digest.
func checkOneWinner(t *testing.T, l pack.Layout, name string, outcomes []error, digests []string) {
	t.Helper()
	winner := -1
	for i, err := range outcomes {
		switch {
		case err == nil && winner >= 0:
			t.Fatalf("%s: writers %d and %d both published 1.0.0, with different bytes", name, winner, i)
		case err == nil:
			winner = i
		case !errors.Is(err, pack.ErrVersionExists):
			t.Fatalf("%s: writer %d: %v, want ErrVersionExists", name, i, err)
		}
	}
	if winner < 0 {
		t.Fatalf("%s: nobody published: %v", name, outcomes)
	}
	if got := storedDigest(t, l, name); got != digests[winner] {
		t.Fatalf("%s: the directory holds %s but writer %d, who was told it published, sent %s", name, got, winner, digests[winner])
	}
	ix := readIndex(t, l, "team/"+name)
	if len(ix.Versions) != 1 || ix.Versions[0].SHA256 != digests[winner] {
		t.Fatalf("%s: the index lists %+v, the directory holds %s", name, ix.Versions, digests[winner])
	}
	if m := mustRead(t, filepath.Join(l.Root, "v1/packs/team", name, "1.0.0", "manifest.json")); !strings.Contains(m, digests[winner]) {
		t.Fatalf("%s: manifest.json does not name the stored tarball:\n%s", name, m)
	}
}

// TestLayoutTwoRootsThroughASymlink is the regression test for two Layout
// values whose Roots are two spellings of one directory (one through a
// symlink) not sharing a lock: publishing different bytes for one tag
// through both succeeded twice in 295 of 300 runs.
func TestLayoutTwoRootsThroughASymlink(t *testing.T) {
	real := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	symlink(t, real, alias)
	layouts := []pack.Layout{{Root: real}, {Root: alias}, {Root: real + string(filepath.Separator) + "."}, {Root: alias}}

	rounds := 40
	if testing.Short() {
		rounds = 8
	}
	for round := 0; round < rounds; round++ {
		name := fmt.Sprintf("p%d", round)
		ref := mustRef(t, "reg.example/team/"+name+":1.0.0")
		tarballs := make([][]byte, len(layouts))
		digests := make([]string, len(layouts))
		for i := range layouts {
			tarballs[i] = buildTarball(t, ref, fmt.Sprintf("writer %d", i))
			digests[i] = hexDigest(tarballs[i])
		}
		outcomes := make([]error, len(layouts))
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i, l := range layouts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, outcomes[i] = l.Publish(ref, tarballs[i], time.Now())
			}()
		}
		close(start)
		wg.Wait()
		checkOneWinner(t, layouts[0], name, outcomes, digests)

		// Different versions of one pack, at once: nobody is in anybody's
		// way, and the index — which each of them reads, extends and
		// rewrites — ends up listing them all.
		multi := name + "-versions"
		start = make(chan struct{})
		for i, l := range layouts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ref := mustRef(t, fmt.Sprintf("reg.example/team/%s:1.%d.0", multi, i))
				tb := buildTarball(t, ref, "x")
				<-start
				_, outcomes[i] = l.Publish(ref, tb, time.Now())
			}()
		}
		close(start)
		wg.Wait()
		for i, err := range outcomes {
			if err != nil {
				t.Fatalf("%s: writer %d: %v", multi, i, err)
			}
		}
		if ix := readIndex(t, layouts[0], "team/"+multi); len(ix.Versions) != len(layouts) {
			t.Fatalf("%s: %d writers published a version each, the index lists %d: %v", multi, len(layouts), len(ix.Versions), ix.Tags())
		}
	}
}

const (
	publishHelperEnv = "MOCKLY_TEST_PUBLISH_HELPER" // root|name|tag|writer|go-file
)

// TestLayoutPublishAcrossProcesses is the regression test for two processes
// on one storage root breaking immutability: both publishing different
// bytes for one tag were both told they had succeeded (137 of 150 runs),
// and in 8 of 150 the index listed one writer's digest while the directory
// held the other's. The pack's file lock now makes them take turns — which
// also keeps the index whole when they publish different versions: each
// reads it, adds its version and rewrites it, and without the lock all but
// one of the additions were lost.
func TestLayoutPublishAcrossProcesses(t *testing.T) {
	if spec := os.Getenv(publishHelperEnv); spec != "" {
		publishHelper(t, spec)
		return
	}
	rounds := 4
	if testing.Short() {
		rounds = 2
	}
	l := pack.Layout{Root: t.TempDir()}
	// race starts one helper process per tag, lets them all go at once and
	// returns each one's outcome and the digest it sent.
	race := func(name string, tags []string) (outcomes []error, digests []string) {
		t.Helper()
		goFile := filepath.Join(t.TempDir(), "go")
		cmds := make([]*exec.Cmd, len(tags))
		outs := make([]*bytes.Buffer, len(tags))
		digests = make([]string, len(tags))
		for i, tag := range tags {
			digests[i] = hexDigest(buildTarball(t, mustRef(t, "reg.example/team/"+name+":"+tag), fmt.Sprintf("process %d", i)))
			cmds[i] = exec.Command(os.Args[0], "-test.run=^TestLayoutPublishAcrossProcesses$", "-test.v")
			cmds[i].Env = append(os.Environ(), publishHelperEnv+"="+strings.Join([]string{l.Root, name, tag, fmt.Sprint(i), goFile}, "|"))
			outs[i] = &bytes.Buffer{}
			cmds[i].Stdout, cmds[i].Stderr = outs[i], outs[i]
			if err := cmds[i].Start(); err != nil {
				t.Fatal(err)
			}
		}
		// Each helper builds its tarball and says so; then they are all
		// let go at once.
		deadline := time.Now().Add(3 * time.Minute)
		for ready := 0; ready < len(tags); {
			ready = 0
			for i := range tags {
				if _, err := os.Stat(fmt.Sprintf("%s.ready%d", goFile, i)); err == nil {
					ready++
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("only %d of %d helpers got ready:\n%s", ready, len(tags), outs[0])
			}
			time.Sleep(5 * time.Millisecond)
		}
		writeFile(t, goFile, "go")
		outcomes = make([]error, len(tags))
		for i, cmd := range cmds {
			err := cmd.Wait()
			out := outs[i].String()
			switch {
			case strings.Contains(out, "PUBLISH-RESULT: ok"):
			case strings.Contains(out, "PUBLISH-RESULT: exists"):
				outcomes[i] = pack.ErrVersionExists
			default:
				t.Fatalf("helper %d: %v\n%s", i, err, out)
			}
		}
		return outcomes, digests
	}
	for round := 0; round < rounds; round++ {
		// One tag, different bytes: one winner.
		name := fmt.Sprintf("p%d", round)
		outcomes, digests := race(name, []string{"1.0.0", "1.0.0", "1.0.0", "1.0.0"})
		checkOneWinner(t, l, name, outcomes, digests)

		// Different tags: everybody publishes, and the index lists them all.
		name += "-versions"
		tags := []string{"1.0.0", "1.1.0", "1.2.0", "2.0.0-rc.1"}
		outcomes, digests = race(name, tags)
		for i, err := range outcomes {
			if err != nil {
				t.Fatalf("%s:%s: %v", name, tags[i], err)
			}
		}
		ix := readIndex(t, l, "team/"+name)
		if len(ix.Versions) != len(tags) {
			t.Fatalf("%s: %d processes published a version each, the index lists %d: %v", name, len(tags), len(ix.Versions), ix.Tags())
		}
		for i, tag := range tags {
			if v := ix.Find(tag); v == nil || v.SHA256 != digests[i] {
				t.Fatalf("%s: the index entry for %s is %+v, want sha256 %s", name, tag, v, digests[i])
			}
		}
		if ix.Latest != "1.2.0" {
			t.Fatalf("%s: latest = %s", name, ix.Latest)
		}
	}
}

func publishHelper(t *testing.T, spec string) {
	parts := strings.Split(spec, "|")
	root, name, tag, writer, goFile := parts[0], parts[1], parts[2], parts[3], parts[4]
	l := pack.Layout{Root: root}
	ref := mustRef(t, "reg.example/team/"+name+":"+tag)
	tb := buildTarball(t, ref, "process "+writer)
	staged := stage(t, l, tb)
	writeFile(t, goFile+".ready"+writer, "")
	for {
		if _, err := os.Stat(goFile); err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	_, err := l.PublishFile(ref, staged, hexDigest(tb), time.Now())
	switch {
	case err == nil:
		fmt.Println("PUBLISH-RESULT: ok")
	case errors.Is(err, pack.ErrVersionExists):
		fmt.Println("PUBLISH-RESULT: exists")
	default:
		t.Fatalf("publish: %v", err)
	}
}

// TestLayoutNeverRemovesAStoredVersion: whatever turns up at the version's
// path at the last moment — from a writer that does not take the lock, an
// operator's cp — a directory holding a tarball is compared, never removed
// to make room. It used to be deleted (os.RemoveAll) and replaced.
func TestLayoutNeverRemovesAStoredVersion(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	mine, theirs := buildTarball(t, ref, "mine"), buildTarball(t, ref, "theirs")
	// What another registry instance would have stored for "theirs" / "mine".
	stored := func(tb []byte) string {
		other := pack.Layout{Root: t.TempDir()}
		if _, err := other.Publish(ref, tb, time.Now()); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(other.Root, "v1/packs/team/api/1.0.0")
	}
	copyDir := func(from, to string) {
		t.Helper()
		entries, err := os.ReadDir(from)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			writeFile(t, filepath.Join(to, e.Name()), mustRead(t, filepath.Join(from, e.Name())))
		}
	}
	publishWith := func(t *testing.T, atRename func(verDir string)) (pack.Layout, error) {
		t.Helper()
		l := pack.Layout{Root: t.TempDir()}
		called := 0
		defer pack.SetLayoutHook(func(point, path string) {
			if point == "rename" {
				if called++; called == 1 {
					atRename(path)
				}
			}
		})()
		_, err := l.PublishFile(ref, stage(t, l, mine), hexDigest(mine), time.Now())
		if called == 0 {
			t.Fatal("the hook was never called: the test proves nothing")
		}
		return l, err
	}
	noLeftovers := func(t *testing.T, l pack.Layout) {
		t.Helper()
		entries, _ := os.ReadDir(filepath.Join(l.Root, "v1/packs/team/api"))
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") {
				t.Errorf("left %s behind", e.Name())
			}
		}
	}

	t.Run("other bytes appear", func(t *testing.T) {
		from := stored(theirs)
		l, err := publishWith(t, func(verDir string) { copyDir(from, verDir) })
		if !errors.Is(err, pack.ErrVersionExists) {
			t.Fatalf("err = %v, want ErrVersionExists", err)
		}
		if got := storedDigest(t, l, "api"); got != hexDigest(theirs) {
			t.Fatalf("the version that was there (%s) was replaced by %s", hexDigest(theirs), got)
		}
		if _, err := os.Stat(filepath.Join(l.Root, "v1/packs/team/api/index.json")); err == nil {
			if ix := readIndex(t, l, "team/api"); len(ix.Versions) > 0 && ix.Versions[0].SHA256 == hexDigest(mine) {
				t.Fatalf("the index lists the refused publish: %+v", ix)
			}
		}
		noLeftovers(t, l)
	})
	t.Run("the same bytes appear", func(t *testing.T) {
		from := stored(mine)
		l, err := publishWith(t, func(verDir string) { copyDir(from, verDir) })
		if err != nil {
			t.Fatalf("identical content already there: %v, want a no-op", err)
		}
		if ix := readIndex(t, l, "team/api"); len(ix.Versions) != 1 || ix.Versions[0].SHA256 != hexDigest(mine) || storedDigest(t, l, "api") != hexDigest(mine) {
			t.Fatalf("index = %+v", ix)
		}
		noLeftovers(t, l)
	})
	t.Run("an empty directory appears", func(t *testing.T) {
		l, err := publishWith(t, func(verDir string) {
			if err := os.Mkdir(verDir, 0o755); err != nil {
				t.Error(err)
			}
		})
		if err != nil || storedDigest(t, l, "api") != hexDigest(mine) {
			t.Fatalf("err = %v", err)
		}
		noLeftovers(t, l)
	})
	t.Run("a directory without a tarball appears", func(t *testing.T) {
		l, err := publishWith(t, func(verDir string) { writeFile(t, filepath.Join(verDir, "manifest.json"), "{") })
		if err != nil || storedDigest(t, l, "api") != hexDigest(mine) {
			t.Fatalf("err = %v", err)
		}
		if got := mustRead(t, filepath.Join(l.Root, "v1/packs/team/api/1.0.0/manifest.json")); !strings.Contains(got, hexDigest(mine)) {
			t.Fatalf("manifest.json = %q", got)
		}
		noLeftovers(t, l)
	})
}

// TestLayoutRepublishIsANoOp: identical bytes for a stored tag change
// nothing on disk — not even the tarball's inode — and leave the staged file
// for the caller.
func TestLayoutRepublishIsANoOp(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	tb := buildTarball(t, ref, "one")
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := l.PublishFile(ref, stage(t, l, tb), "", when); err != nil {
		t.Fatal(err)
	}
	tarball := filepath.Join(l.Root, "v1/packs/team/api/1.0.0/pack.tar.gz")
	before, err := os.Stat(tarball)
	if err != nil {
		t.Fatal(err)
	}
	listing := treeListing(t, l.Root)
	indexBefore := mustRead(t, filepath.Join(l.Root, "v1/packs/team/api/index.json"))

	again := stage(t, l, tb)
	if _, err := l.PublishFile(ref, again, "", when.Add(time.Hour)); err != nil {
		t.Fatalf("republishing identical bytes: %v", err)
	}
	after, err := os.Stat(tarball)
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("the stored tarball was replaced (%v)", err)
	}
	if _, err := os.Stat(again); err != nil {
		t.Fatalf("the staged file of a no-op publish is gone: %v", err)
	}
	if err := os.Remove(again); err != nil {
		t.Fatal(err)
	}
	if got := treeListing(t, l.Root); strings.Join(got, "\n") != strings.Join(listing, "\n") {
		t.Fatalf("storage changed:\n%s", strings.Join(got, "\n"))
	}
	if got := mustRead(t, filepath.Join(l.Root, "v1/packs/team/api/index.json")); got != indexBefore {
		t.Fatalf("index.json changed:\n%s", got)
	}
}

// TestLayoutStoresWhatItValidated: the staged file is inspected, then moved
// into place; if it is no longer the file that was inspected, nothing is
// published.
func TestLayoutStoresWhatItValidated(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	validated, swapped := buildTarball(t, ref, "validated"), buildTarball(t, ref, "swapped in afterwards")
	l := pack.Layout{Root: t.TempDir()}
	defer pack.SetLayoutHook(func(point, path string) {
		if point == "place" {
			if err := os.WriteFile(path, swapped, 0o600); err != nil {
				t.Error(err)
			}
		}
	})()
	_, err := l.PublishFile(ref, stage(t, l, validated), "", time.Now())
	if err == nil || !strings.Contains(err.Error(), "changed while it was being stored") {
		t.Fatalf("err = %v, want the swap detected", err)
	}
	if _, err := os.Stat(filepath.Join(l.Root, "v1/packs/team/api/1.0.0")); !os.IsNotExist(err) {
		t.Fatal("the swapped tarball was published")
	}
	if _, err := os.Stat(filepath.Join(l.Root, "v1/packs/team/api/index.json")); !os.IsNotExist(err) {
		t.Fatal("an index was written for a publish that failed")
	}
}

// TestLayoutPublishFileCopiesWhenItCannotRename injects what a staging area
// on another filesystem does to the rename (EXDEV): the tarball is copied
// instead, and the staged file left for the caller.
func TestLayoutPublishFileCopiesWhenItCannotRename(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	tb := buildTarball(t, ref, "one")
	staged := stage(t, l, tb)
	renames := 0
	defer pack.StubLayoutRename(func(oldpath, newpath string) error {
		renames++
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
	})()
	if _, err := l.PublishFile(ref, staged, hexDigest(tb), time.Now()); err != nil {
		t.Fatal(err)
	}
	if renames != 1 {
		t.Fatalf("%d renames attempted, want 1", renames)
	}
	if storedDigest(t, l, "api") != hexDigest(tb) {
		t.Fatal("stored tarball differs from the source")
	}
	if got, err := os.ReadFile(staged); err != nil || !bytes.Equal(got, tb) {
		t.Fatalf("the staged file was not left alone: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(l.Root, "v1/packs/team/api/1.0.0/pack.tar.gz")); err != nil || (posixPerms && fi.Mode().Perm() != 0o644) {
		t.Fatalf("stored tarball mode: %v, %v", fi, err)
	}
}

// TestLayoutRepairsDamagedMetadata covers what a re-publish (and a
// re-import) of identical bytes does to the documents stored next to the
// tarball: one that is missing, not parseable, or — for the manifest —
// names another tarball is rewritten; one that is fine is kept byte for
// byte. ImportFile used to refuse the corrupt case with ErrVersionExists
// ("stored manifest.json differs") while PublishFile repaired it.
func TestLayoutRepairsDamagedMetadata(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	manifestRaw, infoRaw, tb := upstreamVersion(t, ref, "one")
	otherManifest, _, _ := upstreamVersion(t, ref, "another tarball altogether")
	reindented := bytes.ReplaceAll(manifestRaw, []byte("\n  "), []byte("\n      "))

	for name, tc := range map[string]struct {
		file    string
		damaged []byte // nil: the file is deleted
		// What each operation leaves there ("" = an ErrVersionExists).
		publish, imported string
	}{
		"manifest cut short":                {"manifest.json", []byte("{"), string(manifestRaw), string(manifestRaw)},
		"manifest empty":                    {"manifest.json", []byte(""), string(manifestRaw), string(manifestRaw)},
		"manifest missing":                  {"manifest.json", nil, string(manifestRaw), string(manifestRaw)},
		"manifest of another tarball":       {"manifest.json", otherManifest, string(manifestRaw), string(manifestRaw)},
		"manifest padded over its size cap": {"manifest.json", append(append([]byte(nil), manifestRaw...), bytes.Repeat([]byte(" "), pack.MaxManifestBytes)...), string(manifestRaw), string(manifestRaw)},
		"info padded over its size cap":     {"info.json", append(append([]byte(nil), infoRaw...), bytes.Repeat([]byte(" "), pack.MaxInfoBytes)...), string(infoRaw), string(infoRaw)},
		"manifest formatted differently":    {"manifest.json", reindented, string(reindented), ""},
		"info cut short":                    {"info.json", infoRaw[:len(infoRaw)/2], string(infoRaw), string(infoRaw)},
		"info missing":                      {"info.json", nil, string(infoRaw), string(infoRaw)},
		"info saying something else":        {"info.json", bytes.Replace(infoRaw, []byte(`"description": "d"`), []byte(`"description": "edited"`), 1), "kept", ""},
	} {
		for _, op := range []string{"publish", "import"} {
			t.Run(name+"/"+op, func(t *testing.T) {
				l := pack.Layout{Root: t.TempDir()}
				if err := l.ImportFile(ref, manifestRaw, infoRaw, stage(t, l, tb), time.Now()); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(l.Root, "v1/packs/team/api/1.0.0", tc.file)
				if tc.damaged == nil {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				} else {
					writeFile(t, path, string(tc.damaged))
				}
				var err error
				want := tc.publish
				if op == "publish" {
					_, err = l.PublishFile(ref, stage(t, l, tb), "", time.Now())
				} else {
					want = tc.imported
					err = l.ImportFile(ref, manifestRaw, infoRaw, stage(t, l, tb), time.Now())
				}
				switch {
				case want == "":
					if !errors.Is(err, pack.ErrVersionExists) || !strings.Contains(err.Error(), "stored "+tc.file+" differs") {
						t.Fatalf("err = %v, want ErrVersionExists: valid metadata that differs is a conflict", err)
					}
					if got := mustRead(t, path); got != string(tc.damaged) {
						t.Fatalf("the stored %s was changed", tc.file)
					}
				case err != nil:
					t.Fatalf("err = %v, want the %s repaired", err, tc.file)
				case want == "kept":
					if got := mustRead(t, path); got != string(tc.damaged) {
						t.Fatalf("a usable %s was rewritten:\n%s", tc.file, got)
					}
				default:
					if got := mustRead(t, path); got != want {
						t.Fatalf("%s is now\n%s\nwant\n%s", tc.file, got, want)
					}
				}
			})
		}
	}
}

// TestLayoutImportFileEnforcesMetadataSizeCaps: what a mirror is handed as
// the served documents is bounded like what a client reads.
func TestLayoutImportFileEnforcesMetadataSizeCaps(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	manifestRaw, infoRaw, tb := upstreamVersion(t, ref, "one")
	pad := func(doc []byte, size int) []byte {
		return append(append([]byte(nil), doc...), bytes.Repeat([]byte(" "), size-len(doc))...)
	}
	for name, tc := range map[string]struct {
		manifest, info []byte
		want           string
	}{
		"manifest at the cap":   {pad(manifestRaw, pack.MaxManifestBytes), infoRaw, ""},
		"manifest over the cap": {pad(manifestRaw, pack.MaxManifestBytes+1), infoRaw, "manifest.json for reg.example/team/api:1.0.0 is 262145 bytes, over the 262144-byte limit"},
		"info at the cap":       {manifestRaw, pad(infoRaw, pack.MaxInfoBytes), ""},
		"info over the cap":     {manifestRaw, pad(infoRaw, pack.MaxInfoBytes+1), "info.json for reg.example/team/api:1.0.0 is 2097153 bytes, over the 2097152-byte limit"},
	} {
		t.Run(name, func(t *testing.T) {
			l := pack.Layout{Root: t.TempDir()}
			err := l.ImportFile(ref, tc.manifest, tc.info, stage(t, l, tb), time.Now())
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if _, err := os.Stat(filepath.Join(l.Root, "v1")); !os.IsNotExist(err) {
				t.Fatal("something was stored")
			}
		})
	}
}

// TestLayoutPublishRefusesInfoTooLargeOnceServed: an info.json within every
// limit as bundled (compact) can still be over the size cap in the form the
// registry serves (indented); such a version would be unreadable, and is
// refused.
func TestLayoutPublishRefusesInfoTooLargeOnceServed(t *testing.T) {
	mock := `{"id":"m","protocol":"http","surface":"GET /` + strings.Repeat("p", 150) + `"}`
	info := `{"schema_version":1,"name":"team/api","tag":"1.0.0","mocks":` + repeatJSON(mock, pack.MaxInfoMocks) + `}`
	if len(info) >= pack.MaxInfoBytes {
		t.Fatalf("the fixture is %d bytes as bundled: over the cap already", len(info))
	}
	tb := packWithMetadata(t, okManifestJSON, info)
	if _, err := inspect(t, tb); err != nil {
		t.Fatalf("as bundled it is a valid pack: %v", err)
	}
	l := pack.Layout{Root: t.TempDir()}
	_, err := l.Publish(mustRef(t, "reg.example/team/api:1.0.0"), tb, time.Now())
	if !errors.Is(err, pack.ErrInvalidPack) || !strings.Contains(err.Error(), "info.json is ") || !strings.Contains(err.Error(), "over the 2097152-byte limit") {
		t.Fatalf("err = %v, want ErrInvalidPack about the served info.json's size", err)
	}
	if _, err := os.Stat(filepath.Join(l.Root, "v1")); !os.IsNotExist(err) {
		t.Fatal("something was stored")
	}
}

// TestLayoutRepairKeepsThePublishTime: completing a version whose directory
// already holds the tarball (a crash before its metadata was written) lists
// it with the tarball's time — when it was published — not with the time of
// the repair.
func TestLayoutRepairKeepsThePublishTime(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	tb := buildTarball(t, ref, "one")
	if _, err := l.Publish(ref, tb, time.Now()); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(l.Root, "v1/packs/team/api")
	published := time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(dir, "1.0.0", "pack.tar.gz"), published, published); err != nil {
		t.Fatal(err)
	}
	// The crash: the tarball is there, its manifest and the index are not.
	for _, lost := range []string{"1.0.0/manifest.json", "index.json"} {
		if err := os.Remove(filepath.Join(dir, lost)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := l.Publish(ref, tb, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	ix := readIndex(t, l, "team/api")
	if len(ix.Versions) != 1 || !ix.Versions[0].PublishedAt.Equal(published) {
		t.Fatalf("index = %+v, want 1.0.0 published at %s", ix.Versions, published)
	}
}

// TestLayoutReadIndexIsBounded: an index.json larger than any client reads
// is not read into memory to find that out.
func TestLayoutReadIndexIsBounded(t *testing.T) {
	l := pack.Layout{Root: t.TempDir()}
	if ix, err := l.ReadIndex("team", "api"); err != nil || len(ix.Versions) != 0 {
		t.Fatalf("no index yet: %+v, %v", ix, err)
	}
	publishVersions(t, l, time.Now(), "1.0.0")
	if ix, err := l.ReadIndex("team", "api"); err != nil || len(ix.Versions) != 1 {
		t.Fatalf("ReadIndex = %+v, %v", ix, err)
	}
	indexPath := filepath.Join(l.Root, "v1/packs/team/api/index.json")
	writeFile(t, indexPath, mustRead(t, indexPath)+strings.Repeat(" ", pack.MaxIndexBytes))
	if _, err := l.ReadIndex("team", "api"); err == nil || !strings.Contains(err.Error(), "larger than it may be") {
		t.Fatalf("an index over the size cap: err = %v", err)
	}
	if _, err := l.Reconcile("team", "api"); err == nil || !strings.Contains(err.Error(), "over the 4194304-byte limit") {
		t.Fatalf("Reconcile: err = %v", err)
	}
}
