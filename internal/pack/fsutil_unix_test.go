//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pack_test

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestWriteFileAtomicHonoursTheUmaskForNewFiles: a new file gets what any
// newly created file gets — 0666 less the umask — where it used to be 0644
// whatever the umask said. WriteFileAtomicPerm stays exact.
func TestWriteFileAtomicHonoursTheUmaskForNewFiles(t *testing.T) {
	mode := func(path string) os.FileMode {
		t.Helper()
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	for umask, want := range map[int]os.FileMode{0o022: 0o644, 0o027: 0o640, 0o077: 0o600, 0o002: 0o664, 0: 0o666} {
		dir := t.TempDir()
		old := syscall.Umask(umask)
		fresh := filepath.Join(dir, "fresh")
		err := pack.WriteFileAtomic(fresh, []byte("x"))
		exact := filepath.Join(dir, "exact")
		errExact := pack.WriteFileAtomicPerm(exact, []byte("x"), 0o644)
		existing := filepath.Join(dir, "existing")
		errCreate := os.WriteFile(existing, []byte("x"), 0o666)
		syscall.Umask(old)
		if err != nil || errExact != nil || errCreate != nil {
			t.Fatal(err, errExact, errCreate)
		}
		if m := mode(fresh); m != want {
			t.Errorf("umask %03o: new file has mode %03o, want %03o", umask, m, want)
		}
		if m := mode(existing); m != want {
			t.Fatalf("umask %03o: os.WriteFile itself gave %03o; the test's premise is off", umask, m)
		}
		if m := mode(exact); m != 0o644 {
			t.Errorf("umask %03o: WriteFileAtomicPerm(0644) gave %03o, want exactly 644", umask, m)
		}
		// Rewriting keeps the file's mode, whatever the umask is by then.
		old = syscall.Umask(0o077)
		err = pack.WriteFileAtomic(fresh, []byte("y"))
		syscall.Umask(old)
		if err != nil {
			t.Fatal(err)
		}
		if m := mode(fresh); m != want {
			t.Errorf("umask %03o: rewriting changed the mode to %03o", umask, m)
		}
		noTempsLeft(t, dir, "exact", "existing", "fresh")
	}
}

// TestWriteFileAtomicKeepsTheOwner is the regression test for the rename
// route handing a file to whoever rewrote it: root rewriting a user's
// mockly.lock left a root-owned file the user's next write could not
// replace in a sticky directory. The new file is given back to the old
// owner; where that isn't permitted, the write still succeeds.
//
// Changing owners for real takes root; this version injects the ownership
// (TestWriteFileAtomicKeepsTheOwnerAsRoot does it for real, where it can).
func TestWriteFileAtomicKeepsTheOwner(t *testing.T) {
	type chown struct {
		name     string
		uid, gid int
	}
	run := func(t *testing.T, ownerOfOriginal func(uid, gid int) (int, int), chownErr error) (calls []chown, path string) {
		t.Helper()
		dir := t.TempDir()
		path = filepath.Join(dir, "mockly.lock")
		writeFile(t, path, "old")
		defer pack.StubOwnership(func(fi os.FileInfo) (int, int, bool) {
			st := fi.Sys().(*syscall.Stat_t)
			if fi.Name() == "mockly.lock" {
				uid, gid := ownerOfOriginal(int(st.Uid), int(st.Gid))
				return uid, gid, true
			}
			return int(st.Uid), int(st.Gid), true
		}, nil, func(name string, uid, gid int) error {
			calls = append(calls, chown{name, uid, gid})
			return chownErr
		})()
		if err := pack.WriteFileAtomic(path, []byte("new")); err != nil {
			t.Fatalf("WriteFileAtomic: %v", err)
		}
		if got := mustRead(t, path); got != "new" {
			t.Fatalf("content = %q", got)
		}
		noTempsLeft(t, dir, "mockly.lock")
		return calls, path
	}

	t.Run("another user's file", func(t *testing.T) {
		calls, path := run(t, func(uid, gid int) (int, int) { return 4242, 4343 }, nil)
		if len(calls) != 1 || calls[0].uid != 4242 || calls[0].gid != 4343 {
			t.Fatalf("chown calls = %+v, want one giving the new file to 4242:4343", calls)
		}
		if base := filepath.Base(calls[0].name); !strings.HasPrefix(base, ".mockly.lock.tmp-") || filepath.Dir(calls[0].name) != filepath.Dir(path) {
			t.Fatalf("chown was applied to %s, want the temp file (before it is renamed into place)", calls[0].name)
		}
	})
	t.Run("another group only", func(t *testing.T) {
		calls, _ := run(t, func(uid, gid int) (int, int) { return uid, 4343 }, nil)
		if len(calls) != 1 || calls[0].uid != os.Geteuid() || calls[0].gid != 4343 {
			t.Fatalf("chown calls = %+v", calls)
		}
	})
	t.Run("not permitted", func(t *testing.T) {
		calls, _ := run(t, func(uid, gid int) (int, int) { return 4242, 4343 }, &os.PathError{Op: "chown", Err: syscall.EPERM})
		if len(calls) != 1 {
			t.Fatalf("chown calls = %+v, want one attempt", calls)
		}
	})
	t.Run("own file", func(t *testing.T) {
		calls, _ := run(t, func(uid, gid int) (int, int) { return uid, gid }, nil)
		if len(calls) != 0 {
			t.Fatalf("chown calls = %+v, want none: nothing changes hands", calls)
		}
	})
	t.Run("new file", func(t *testing.T) {
		var calls int
		defer pack.StubOwnership(nil, nil, func(string, int, int) error { calls++; return nil })()
		if err := pack.WriteFileAtomic(filepath.Join(t.TempDir(), "new"), []byte("x")); err != nil {
			t.Fatal(err)
		}
		if calls != 0 {
			t.Fatalf("%d chown calls for a file that replaces nothing", calls)
		}
	})
}

func TestWriteFileAtomicKeepsTheOwnerAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skipf("SKIPPED: giving a file to another user takes root and this runs as uid %d; the logic is covered with injected ownership by TestWriteFileAtomicKeepsTheOwner", os.Geteuid())
	}
	path := filepath.Join(t.TempDir(), "mockly.lock")
	writeFile(t, path, "old")
	if err := os.Chown(path, 4242, 4343); err != nil {
		t.Skipf("SKIPPED: chown is not permitted here even as root (%v); covered with injected ownership by TestWriteFileAtomicKeepsTheOwner", err)
	}
	if err := pack.WriteFileAtomic(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st := fi.Sys().(*syscall.Stat_t); st.Uid != 4242 || st.Gid != 4343 || mustRead(t, path) != "new" {
		t.Fatalf("after root rewrote it the file belongs to %d:%d, want 4242:4343", st.Uid, st.Gid)
	}
}

// TestWriteFileAtomicRefusesPlantedSymlinks is the regression test for
// writing through a symlink somebody else put in a shared directory, which
// the kernel's fs.protected_symlinks refuses for open(2) and which resolving
// the link by hand bypassed.
//
// A second user takes root to arrange; here the current user is made to
// look like somebody else instead (TestWriteFileAtomicRefusesPlantedSymlinksAsRoot
// does it for real, where it can).
func TestWriteFileAtomicRefusesPlantedSymlinks(t *testing.T) {
	setup := func(t *testing.T, dirMode os.FileMode) (link, target string) {
		t.Helper()
		base := t.TempDir()
		shared := filepath.Join(base, "shared")
		if err := os.Mkdir(shared, 0o755); err != nil {
			t.Fatal(err)
		}
		target = filepath.Join(base, "victim.txt")
		writeFile(t, target, "victim's content")
		link = filepath.Join(shared, "mockly.lock")
		symlink(t, target, link)
		if err := os.Chmod(shared, dirMode); err != nil { // Chmod, not Mkdir: the umask must not interfere
			t.Fatal(err)
		}
		return link, target
	}
	somebodyElse := func() int { return os.Geteuid() + 1 }

	for name, dirMode := range map[string]os.FileMode{
		"world-writable directory":        0o777,
		"sticky world-writable directory": 0o777 | os.ModeSticky,
		"group-writable directory":        0o775,
		"other-writable only":             0o757,
	} {
		t.Run(name, func(t *testing.T) {
			link, target := setup(t, dirMode)
			defer pack.StubOwnership(nil, somebodyElse, nil)()
			err := pack.WriteFileAtomic(link, []byte("overwritten"))
			if err == nil || !strings.Contains(err.Error(), "refusing to write through a symbolic link owned by another user") {
				t.Fatalf("err = %v, want the link refused", err)
			}
			if got := mustRead(t, target); got != "victim's content" {
				t.Fatalf("the link's target was written: %q", got)
			}
			if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Fatal("the link was replaced")
			}
		})
	}
	t.Run("directory only its owner can write", func(t *testing.T) {
		// Whoever made the link owns the directory or is root: not planted.
		link, target := setup(t, 0o755)
		defer pack.StubOwnership(nil, somebodyElse, nil)()
		if err := pack.WriteFileAtomic(link, []byte("through")); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, target); got != "through" {
			t.Fatalf("target = %q", got)
		}
	})
	t.Run("own link in a shared directory", func(t *testing.T) {
		link, target := setup(t, 0o777|os.ModeSticky)
		if err := pack.WriteFileAtomic(link, []byte("through")); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, target); got != "through" {
			t.Fatalf("target = %q", got)
		}
	})
	t.Run("planted link in a chain", func(t *testing.T) {
		// mine -> shared/planted -> victim: the second hop is the planted one.
		link, target := setup(t, 0o777)
		mine := filepath.Join(t.TempDir(), "mine.lock")
		symlink(t, link, mine)
		if err := os.Chmod(filepath.Dir(mine), 0o700); err != nil {
			t.Fatal(err)
		}
		defer pack.StubOwnership(nil, somebodyElse, nil)()
		if err := pack.WriteFileAtomic(mine, []byte("overwritten")); err == nil || mustRead(t, target) != "victim's content" {
			t.Fatalf("err = %v, target = %q", err, mustRead(t, target))
		}
	})
}

func TestWriteFileAtomicRefusesPlantedSymlinksAsRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skipf("SKIPPED: making a symlink that belongs to another user takes root and this runs as uid %d; the logic is covered with an injected uid by TestWriteFileAtomicRefusesPlantedSymlinks", os.Geteuid())
	}
	base := t.TempDir()
	shared := filepath.Join(base, "shared")
	if err := os.Mkdir(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shared, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "victim.txt")
	writeFile(t, target, "victim's content")
	link := filepath.Join(shared, "mockly.lock")
	symlink(t, target, link)
	if err := os.Lchown(link, 4242, 4343); err != nil {
		t.Skipf("SKIPPED: lchown is not permitted here even as root (%v); covered with an injected uid by TestWriteFileAtomicRefusesPlantedSymlinks", err)
	}
	if err := pack.WriteFileAtomic(link, []byte("overwritten")); err == nil || mustRead(t, target) != "victim's content" {
		t.Fatalf("err = %v, target = %q", err, mustRead(t, target))
	}
}

// TestWriteFileAtomicRefusesAPipe: opening a named pipe for writing waits
// for a reader, for ever. The pipe is refused on sight — it is not even
// opened, which would itself be an effect: it would wake a writer waiting
// on the other end.
func TestWriteFileAtomicRefusesAPipe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mockly.lock")
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Skipf("SKIPPED: this test needs a named pipe and mkfifo failed here (%v); the refusal of non-regular files is covered for directories and devices by TestWriteFileAtomicRefusesNonRegularTargets", err)
	}
	// Somebody else waiting to write to the pipe: their open returns as
	// soon as anybody opens it for reading.
	woken := make(chan struct{})
	go func() {
		if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
			f.Close() //nolint:errcheck,gosec
		}
		close(woken)
	}()
	defer func() { // let that goroutine go at the end
		if f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			<-woken
			f.Close() //nolint:errcheck,gosec
		}
	}()
	time.Sleep(100 * time.Millisecond) // let it get into its open

	done := make(chan error, 1)
	go func() { done <- pack.WriteFileAtomic(path, []byte("content")) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "it is a named pipe, not a regular file") {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("writing to a named pipe blocks")
	}
	select {
	case <-woken:
		t.Fatal("the pipe was opened: a writer waiting on it was woken")
	case <-time.After(300 * time.Millisecond):
	}
	if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatal("the pipe was replaced")
	}
}

// TestWriteFileAtomicWaitsForTheFilesLock: both routes take the same lock —
// the file's own — and so exclude each other (and any other process holding
// it). A writer that waited for a lock on a file that has meanwhile been
// replaced takes the new file's lock before it writes.
func TestWriteFileAtomicWaitsForTheFilesLock(t *testing.T) {
	for _, route := range []string{"rename", "in place"} {
		t.Run(route, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mockly.lock")
			writeFile(t, path, "old")
			if route == "in place" {
				forceInPlace(t)
			}
			unlock := pack.LockWriteTarget(path)
			done := make(chan error, 1)
			go func() { done <- pack.WriteFileAtomic(path, []byte("new")) }()
			select {
			case err := <-done:
				unlock()
				t.Fatalf("the write went ahead (err = %v) while the file's lock was held", err)
			case <-time.After(300 * time.Millisecond):
			}
			if got := mustRead(t, path); got != "old" {
				t.Fatalf("content = %q while the lock is held", got)
			}

			// While it waits, the file is replaced (what a rename-route
			// writer does) and the replacement is locked too.
			replacement := path + ".replacement"
			writeFile(t, replacement, "replaced")
			if err := os.Rename(replacement, path); err != nil {
				t.Fatal(err)
			}
			unlockNew := pack.LockWriteTarget(path)
			unlock()
			select {
			case err := <-done:
				unlockNew()
				t.Fatalf("the write went ahead (err = %v) holding only the lock of the file that was replaced", err)
			case <-time.After(300 * time.Millisecond):
			}
			if got := mustRead(t, path); got != "replaced" {
				t.Fatalf("content = %q while the new file's lock is held", got)
			}
			unlockNew()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the write never went ahead after the locks were released")
			}
			if got := mustRead(t, path); got != "new" {
				t.Fatalf("content = %q", got)
			}
		})
	}
	// A file that does not exist has no lock to wait for.
	path := filepath.Join(t.TempDir(), "new.lock")
	pack.LockWriteTarget(path)()
	if err := pack.WriteFileAtomic(path, []byte("x")); err != nil {
		t.Fatal(err)
	}
}

const lockHolderEnv = "MOCKLY_TEST_HOLD_WRITE_LOCK"

// TestWriteFileAtomicWaitsForAnotherProcess: the write lock is the file's
// flock, so it holds between processes — two mockly processes (or two
// containers sharing a bind-mounted mockly.lock) take turns.
func TestWriteFileAtomicWaitsForAnotherProcess(t *testing.T) {
	if path := os.Getenv(lockHolderEnv); path != "" {
		unlock := pack.LockWriteTarget(path)
		os.Stdout.WriteString("locked\n")          //nolint:errcheck,gosec
		bufio.NewReader(os.Stdin).ReadString('\n') //nolint:errcheck,gosec // until the parent says so
		unlock()
		return
	}
	for _, route := range []string{"rename", "in place"} {
		t.Run(route, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mockly.lock")
			writeFile(t, path, "old")
			if route == "in place" {
				forceInPlace(t)
			}
			holder := exec.Command(os.Args[0], "-test.run=^TestWriteFileAtomicWaitsForAnotherProcess$")
			holder.Env = append(os.Environ(), lockHolderEnv+"="+path)
			stdin, err := holder.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := holder.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := holder.Start(); err != nil {
				t.Fatal(err)
			}
			defer holder.Wait() //nolint:errcheck
			defer stdin.Close() //nolint:errcheck
			if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "locked\n" {
				t.Fatalf("the lock holder said %q (%v)", line, err)
			}

			done := make(chan error, 1)
			go func() { done <- pack.WriteFileAtomic(path, []byte("new")) }()
			select {
			case err := <-done:
				t.Fatalf("the write went ahead (err = %v) while another process held the file's lock", err)
			case <-time.After(500 * time.Millisecond):
			}
			if got := mustRead(t, path); got != "old" {
				t.Fatalf("content = %q while another process holds the lock", got)
			}
			if _, err := stdin.Write([]byte("\n")); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(60 * time.Second):
				t.Fatal("the write never went ahead after the other process released the lock")
			}
			if got := mustRead(t, path); got != "new" {
				t.Fatalf("content = %q", got)
			}
		})
	}
}

// TestWriteFileAtomicWithoutALockableFile: not being able to lock is not an
// error — an unreadable but writable file is still written.
func TestWriteFileAtomicWithoutALockableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("SKIPPED: file permissions do not bind root, so a write-only file can't be set up; the in-place route's handling of unreadable files is not covered when running as root")
	}
	path := filepath.Join(t.TempDir(), "writeonly")
	writeFile(t, path, "old content")
	if err := os.Chmod(path, 0o200); err != nil {
		t.Fatal(err)
	}
	forceInPlace(t)
	if err := pack.WriteFileAtomic(path, []byte("new")); err != nil {
		t.Fatalf("write-only file, in place: %v", err)
	}
	// A failed write can't put back what could not be read, and says so.
	defer pack.StubInPlaceWrite(func(f *os.File, data []byte) (int, error) {
		return 0, &os.PathError{Op: "write", Path: f.Name(), Err: syscall.ENOSPC}
	})()
	err := pack.WriteFileAtomic(path, []byte("newer"))
	if !errors.Is(err, syscall.ENOSPC) || !strings.Contains(err.Error(), "could not be read beforehand") {
		t.Fatalf("err = %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, path); got != "new" {
		t.Fatalf("content = %q", got)
	}
}
