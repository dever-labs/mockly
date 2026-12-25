package pack_test

import (
	"os"
	"os/exec"
	"path/filepath"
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
	unshare, err := exec.LookPath("unshare")
	if err != nil {
		t.Skip("unshare(1) not available")
	}
	if out, err := exec.Command(unshare, "--user", "--map-root-user", "--mount", "true").CombinedOutput(); err != nil {
		t.Skipf("unprivileged mount namespaces not available: %v: %s", err, out)
	}
	dir := t.TempDir()
	cmd := exec.Command(unshare, "--user", "--map-root-user", "--mount",
		os.Args[0], "-test.run=^TestWriteFileAtomicOnBindMountedFile$", "-test.v")
	cmd.Env = append(os.Environ(), bindMountHelperEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	if strings.Contains(string(out), "SKIP-BIND-MOUNT") {
		t.Skipf("bind mount not permitted here: %s", out)
	}
	if err != nil {
		t.Fatalf("in the mount namespace: %v\n%s", err, out)
	}
	// The write went through the mount to the host-side file.
	if got := mustRead(t, filepath.Join(dir, "host", "mockly.lock")); !strings.Contains(got, "h.io/a/b") {
		t.Fatalf("host-side lock = %q, want the saved lock", got)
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
		t.Logf("SKIP-BIND-MOUNT: %v", err)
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
	lf.Upsert(pack.LockEntry{Ref: "h.io/a/b", Tag: "1.0.0", ResolvedTag: "1.0.0", Integrity: "sha256-aa", ManifestIntegrity: "sha256-bb"})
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
