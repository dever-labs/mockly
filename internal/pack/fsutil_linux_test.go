package pack_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

const bindMountHelperEnv = "MOCKLY_TEST_BIND_MOUNT_DIR"

// TestWriteFileAtomicOnBindMountedFile is the regression test for
// `docker run -v ./mockly.lock:/app/mockly.lock`: the lock is a mount point,
// so renaming a temp file over it fails with EBUSY, and saving it must fall
// back to writing it in place.
//
// It needs a real bind mount, which takes a mount namespace: the test
// re-executes itself under `unshare --user --map-root-user --mount` (no
// privileges needed where unprivileged user namespaces are allowed) and
// skips where that isn't possible. The same failure is simulated, without a
// mount, in TestWriteFileAtomicFallsBackWhenRenameIsImpossible.
func TestWriteFileAtomicOnBindMountedFile(t *testing.T) {
	if dir := os.Getenv(bindMountHelperEnv); dir != "" {
		bindMountHelper(t, dir)
		return
	}
	dir := t.TempDir()
	inMountNamespace(t, "TestWriteFileAtomicOnBindMountedFile", bindMountHelperEnv+"="+dir,
		"the EBUSY a bind-mounted file gives is injected instead by TestWriteFileAtomicFallsBackWhenRenameIsImpossible")
	// The write went through the mount to the host-side file.
	if got := mustRead(t, filepath.Join(dir, "host", "mockly.lock")); !strings.Contains(got, "h.io/a/b") {
		t.Fatalf("host-side lock = %q, want the saved lock", got)
	}
}

// inMountNamespace re-executes the named test of this binary as root in a
// fresh user and mount namespace (`unshare --user --map-root-user --mount`),
// with env added to its environment, and fails the calling test if it
// fails. Where that can't be done — no unshare(1), unprivileged user
// namespaces disabled, or the helper reporting that a mount was refused —
// the calling test is skipped, saying why and (covered) what tests the same
// logic without a namespace.
func inMountNamespace(t *testing.T, test, env, covered string) {
	t.Helper()
	unshare, err := exec.LookPath("unshare")
	if err != nil {
		t.Skipf("SKIPPED: this test needs a mount namespace and unshare(1) is not installed (%v); %s", err, covered)
	}
	if out, err := exec.Command(unshare, "--user", "--map-root-user", "--mount", "true").CombinedOutput(); err != nil {
		t.Skipf("SKIPPED: this test needs a mount namespace and unprivileged user namespaces are not available here (%v: %s); %s", err, strings.TrimSpace(string(out)), covered)
	}
	cmd := exec.Command(unshare, "--user", "--map-root-user", "--mount", os.Args[0], "-test.run=^"+test+"$", "-test.v")
	cmd.Env = append(os.Environ(), env)
	out, err := cmd.CombinedOutput()
	if i := strings.Index(string(out), "SKIP-MOUNT"); i >= 0 {
		line, _, _ := strings.Cut(string(out)[i:], "\n")
		t.Skipf("SKIPPED: the mount this test needs was refused inside the namespace (%s); %s", line, covered)
	}
	if err != nil {
		t.Fatalf("in the mount namespace: %v\n%s", err, out)
	}
}

// bindMountHelper runs inside the mount namespace: it bind-mounts
// host/mockly.lock over app/mockly.lock and saves a lock there.
func bindMountHelper(t *testing.T, dir string) {
	src := filepath.Join(dir, "host", "mockly.lock")
	dst := filepath.Join(dir, "app", "mockly.lock")
	writeFile(t, src, "version: 1\npacks: []\n")
	writeFile(t, dst, "")
	if err := syscall.Mount(src, dst, "", syscall.MS_BIND, ""); err != nil {
		t.Logf("SKIP-MOUNT: bind mount: %v", err)
		return
	}
	defer syscall.Unmount(dst, 0) //nolint:errcheck // the namespace goes away anyway

	// Prove the premise: a rename onto the mount point is refused.
	tmp := filepath.Join(dir, "app", "probe")
	writeFile(t, tmp, "x")
	if err := os.Rename(tmp, dst); err == nil {
		t.Fatal("rename over a bind-mounted file succeeded; the test proves nothing here")
	}

	lf := &pack.LockFile{}
	lf.Upsert(pack.LockEntry{Ref: "h.io/a/b", Tag: "1.0.0", ResolvedTag: "1.0.0", Integrity: fakeDigest("aa"), ManifestIntegrity: fakeDigest("bb")})
	if err := lf.Save(dst); err != nil {
		t.Fatalf("saving a bind-mounted mockly.lock: %v", err)
	}
	got, err := pack.LoadLock(dst)
	if err != nil || got.Find("h.io/a/b") == nil {
		t.Fatalf("LoadLock = %+v, %v", got, err)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "app"))
	if len(entries) != 2 { // mockly.lock and the probe
		t.Fatalf("temp files left next to the mount point: %v", entries)
	}
}

const fullFilesystemHelperEnv = "MOCKLY_TEST_FULL_FS_DIR"

// TestWriteFileAtomicOnAFullFilesystem is the real thing behind
// TestWriteInPlaceFailureLeavesThePreviousContent: a mockly.lock that is a
// single-file bind mount (so it can only be written in place) from a
// filesystem with no room for the new, longer content. The write fails
// halfway; the lock must come out of it exactly as it went in. It used to
// come out as 8192 bytes of the new content.
func TestWriteFileAtomicOnAFullFilesystem(t *testing.T) {
	if dir := os.Getenv(fullFilesystemHelperEnv); dir != "" {
		fullFilesystemHelper(t, dir)
		return
	}
	inMountNamespace(t, "TestWriteFileAtomicOnAFullFilesystem", fullFilesystemHelperEnv+"="+t.TempDir(),
		"the write failing halfway is injected instead by TestWriteInPlaceFailureLeavesThePreviousContent")
}

func fullFilesystemHelper(t *testing.T, dir string) {
	host, app := filepath.Join(dir, "host"), filepath.Join(dir, "app")
	for _, d := range []string{host, app} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	page := os.Getpagesize()
	if err := syscall.Mount("tmpfs", host, "tmpfs", 0, "size="+strconv.Itoa(8*page)); err != nil {
		t.Logf("SKIP-MOUNT: tmpfs: %v", err)
		return
	}
	defer syscall.Unmount(host, 0) //nolint:errcheck // the namespace goes away anyway

	src, dst := filepath.Join(host, "mockly.lock"), filepath.Join(app, "mockly.lock")
	original := strings.Repeat("the lock as it was\n", page/19+70) // a bit over one page
	writeFile(t, src, original)
	// Fill the filesystem to the last block.
	filler, err := os.Create(filepath.Join(host, "filler"))
	if err != nil {
		t.Fatal(err)
	}
	block := make([]byte, 512)
	for err == nil {
		_, err = filler.Write(block)
	}
	filler.Close() //nolint:errcheck,gosec
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("filling the filesystem: %v", err)
	}
	writeFile(t, dst, "")
	if err := syscall.Mount(src, dst, "", syscall.MS_BIND, ""); err != nil {
		t.Logf("SKIP-MOUNT: bind mount: %v", err)
		return
	}
	defer syscall.Unmount(dst, 0) //nolint:errcheck

	replacement := strings.Repeat("A NEW AND LONGER LOCK\n", 5*page/22)
	err = pack.WriteFileAtomic(dst, []byte(replacement))
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("err = %v, want ENOSPC: the premise (no room for the new content) does not hold", err)
	}
	if !strings.Contains(err.Error(), "its previous content was put back") {
		t.Errorf("err = %v, want it to say the previous content was put back", err)
	}
	if got := mustRead(t, src); got != original {
		t.Fatalf("after the failed write the lock holds %d bytes starting %.30q; want its previous %d bytes intact", len(got), got, len(original))
	}
	// Something that fits is still written.
	if err := pack.WriteFileAtomic(dst, []byte("short\n")); err != nil || mustRead(t, src) != "short\n" {
		t.Fatalf("a write that fits: %v, content %q", err, mustRead(t, src))
	}
}
