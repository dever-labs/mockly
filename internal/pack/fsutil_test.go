package pack_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// noTempsLeft fails the test if dir holds anything but the named entries.
func noTempsLeft(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if len(got) != len(want) {
		t.Fatalf("directory holds %v, want %v", got, want)
	}
}

// TestWriteFileAtomicFallsBackWhenRenameIsImpossible simulates, through the
// rename hook, the errors a single-file bind mount (EBUSY), a file on another
// filesystem than its directory (EXDEV) and a restricted directory (EACCES,
// EPERM) produce: the file is then overwritten in place, as a plain write
// used to. (The real bind mount is in fsutil_linux_test.go.)
func TestWriteFileAtomicFallsBackWhenRenameIsImpossible(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EBUSY, syscall.EXDEV, syscall.EACCES, syscall.EPERM} {
		t.Run(errno.Error(), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "mockly.lock")
			writeFile(t, path, "old content, longer than the new one")
			renames := 0
			defer pack.StubAtomicWrite(func(oldpath, newpath string) error {
				renames++
				return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: errno}
			}, nil, nil)()

			if err := pack.WriteFileAtomic(path, []byte("new")); err != nil {
				t.Fatalf("WriteFileAtomic: %v", err)
			}
			if renames != 1 {
				t.Fatalf("rename attempted %d times, want 1 (the atomic route is tried first)", renames)
			}
			if got := mustRead(t, path); got != "new" {
				t.Fatalf("content = %q, want it overwritten in place", got)
			}
			noTempsLeft(t, dir, "mockly.lock")
		})
	}
}

// TestWriteFileAtomicDoesNotMaskGenuineFailures: only the enumerated errors
// fall back. Anything else is reported, and the existing file is untouched.
func TestWriteFileAtomicDoesNotMaskGenuineFailures(t *testing.T) {
	t.Run("rename fails with ENOSPC", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "mockly.lock")
		writeFile(t, path, "old")
		defer pack.StubAtomicWrite(func(oldpath, newpath string) error {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.ENOSPC}
		}, nil, nil)()
		err := pack.WriteFileAtomic(path, []byte("new"))
		if !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("err = %v, want ENOSPC", err)
		}
		if got := mustRead(t, path); got != "old" {
			t.Fatalf("content = %q: a failed write must leave the file alone", got)
		}
		noTempsLeft(t, dir, "mockly.lock")
	})
	t.Run("temp file fails with ENOSPC", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "mockly.lock")
		writeFile(t, path, "old")
		defer pack.StubAtomicWrite(nil, func(dir, pattern string) (*os.File, error) {
			return nil, &os.PathError{Op: "open", Path: dir, Err: syscall.ENOSPC}
		}, nil)()
		if err := pack.WriteFileAtomic(path, []byte("new")); !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("err = %v, want ENOSPC", err)
		}
		if got := mustRead(t, path); got != "old" {
			t.Fatalf("content = %q: a failed write must leave the file alone", got)
		}
	})
	t.Run("no fallback can create a file that does not exist", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "mockly.lock")
		defer pack.StubAtomicWrite(nil, func(dir, pattern string) (*os.File, error) {
			return nil, &os.PathError{Op: "open", Path: dir, Err: syscall.EROFS}
		}, nil)()
		if err := pack.WriteFileAtomic(path, []byte("new")); !errors.Is(err, syscall.EROFS) {
			t.Fatalf("err = %v, want EROFS", err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("the file was created (stat err = %v)", err)
		}
	})
	t.Run("missing directory", func(t *testing.T) {
		err := pack.WriteFileAtomic(filepath.Join(t.TempDir(), "nope", "mockly.lock"), []byte("new"))
		if !os.IsNotExist(err) {
			t.Fatalf("err = %v, want not-exist", err)
		}
	})
}

// TestWriteFileAtomicReadOnlyFilesystemDirectory simulates a file that is
// writable (its own mount) inside a directory on a read-only filesystem
// (`docker run --read-only -v ./mockly.lock:/app/mockly.lock`).
func TestWriteFileAtomicReadOnlyFilesystemDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mockly.lock")
	writeFile(t, path, "old")
	defer pack.StubAtomicWrite(nil, func(dir, pattern string) (*os.File, error) {
		return nil, &os.PathError{Op: "open", Path: dir, Err: syscall.EROFS}
	}, nil)()
	if err := pack.WriteFileAtomic(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, path); got != "new" {
		t.Fatalf("content = %q", got)
	}
}

// TestWriteFileAtomicWritableFileInUnwritableDirectory is the real thing: no
// temp file can be created next to the file, but the file itself is ours to
// write.
func TestWriteFileAtomicWritableFileInUnwritableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skipf("SKIPPED: this test needs a directory that can't be written to, and directory permissions don't bind here (%s, uid %d); the same failure is injected by TestWriteFileAtomicReadOnlyFilesystemDirectory", runtime.GOOS, os.Geteuid())
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "mockly.lock")
	writeFile(t, path, "old content")
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755) //nolint:errcheck // so TempDir cleanup works

	if err := pack.WriteFileAtomic(path, []byte("new")); err != nil {
		t.Fatalf("writable file in a read-only directory: %v", err)
	}
	if got := mustRead(t, path); got != "new" {
		t.Fatalf("content = %q", got)
	}
	// A file that doesn't exist there can't be created, and says why.
	if err := pack.WriteFileAtomic(filepath.Join(dir, "other.lock"), []byte("x")); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("new file in a read-only directory: err = %v, want permission denied", err)
	}
	// Nor is a read-only file in a read-only directory "writable".
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	err := pack.WriteFileAtomic(path, []byte("newer"))
	if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "in place failed too") {
		t.Fatalf("read-only file: err = %v, want permission denied from both routes", err)
	}
	if got := mustRead(t, path); got != "new" {
		t.Fatalf("content = %q after a failed write", got)
	}
}

func TestWriteFileAtomicWritesThroughSymlinks(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	// link -> hop (relative) -> real/target.lock, which does not exist yet.
	link := filepath.Join(dir, "mockly.lock")
	hop := filepath.Join(dir, "hop")
	if err := os.Symlink("hop", link); err != nil {
		t.Skipf("SKIPPED: this test needs symbolic links, which can't be created here (%v); writing through links is not covered on this platform", err)
	}
	if err := os.Symlink(filepath.Join("real", "target.lock"), hop); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(real, "target.lock")

	if err := pack.WriteFileAtomic(link, []byte("one")); err != nil {
		t.Fatalf("dangling symlink: %v", err)
	}
	for _, l := range []string{link, hop} {
		if fi, err := os.Lstat(l); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s is no longer a symlink (err %v)", filepath.Base(l), err)
		}
	}
	if got := mustRead(t, target); got != "one" {
		t.Fatalf("target = %q, want the dangling link's target created", got)
	}
	if fi, _ := os.Stat(target); posixPerms && fi.Mode().Perm() != 0o644 {
		t.Errorf("new file mode = %o, want 644", fi.Mode().Perm())
	}
	if err := pack.WriteFileAtomic(link, []byte("two")); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, target); got != "two" {
		t.Fatalf("target = %q after the second write", got)
	}
	noTempsLeft(t, real, "target.lock")
	noTempsLeft(t, dir, "real", "mockly.lock", "hop")

	// A link that points at itself is an error, not a hang.
	loop := filepath.Join(dir, "loop")
	if err := os.Symlink("loop", loop); err != nil {
		t.Fatal(err)
	}
	if err := pack.WriteFileAtomic(loop, []byte("x")); err == nil {
		t.Fatal("a symlink loop was written")
	}
}

// TestWriteFileAtomicFollowsARelativeLinkFromItsRealDirectory: a relative
// link in a directory reached through a linked directory is resolved from
// the directory it really is in, as the OS resolves it: ".." in it climbs
// from there, not from the linked directory's name.
func TestWriteFileAtomicFollowsARelativeLinkFromItsRealDirectory(t *testing.T) {
	dir := t.TempDir()
	// real/sub/mockly.lock -> ../target.lock, i.e. real/target.lock;
	// project/sub -> real/sub. Lexically, project/sub/../target.lock is
	// project/target.lock: the wrong file.
	realSub := filepath.Join(dir, "real", "sub")
	project := filepath.Join(dir, "project")
	for _, d := range []string{realSub, project} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join("..", "target.lock"), filepath.Join(realSub, "mockly.lock")); err != nil {
		t.Skipf("SKIPPED: this test needs symbolic links, which can't be created here (%v)", err)
	}
	if err := os.Symlink(realSub, filepath.Join(project, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := pack.WriteFileAtomic(filepath.Join(project, "sub", "mockly.lock"), []byte("through")); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, filepath.Join(dir, "real", "target.lock")); got != "through" {
		t.Fatalf("real/target.lock = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(project, "target.lock")); !os.IsNotExist(err) {
		t.Fatalf("project/target.lock was written (lstat: %v): the link was resolved from the linked directory's name", err)
	}
	if fi, err := os.Lstat(filepath.Join(realSub, "mockly.lock")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced (err %v)", err)
	}
}

func TestWriteFileAtomicPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SKIPPED: this test is about POSIX permission bits, which Windows does not have; nothing to cover there")
	}
	dir := t.TempDir()
	mode := func(path string) os.FileMode {
		t.Helper()
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}

	fresh := filepath.Join(dir, "fresh")
	if err := pack.WriteFileAtomic(fresh, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if m := mode(fresh); m != 0o644 {
		t.Errorf("new file via WriteFileAtomic: mode %o, want 644", m)
	}

	private := filepath.Join(dir, "private")
	writeFile(t, private, "x") // 0644
	if err := os.Chmod(private, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := pack.WriteFileAtomic(private, []byte("y")); err != nil {
		t.Fatal(err)
	}
	if m := mode(private); m != 0o600 {
		t.Errorf("existing 600 file via WriteFileAtomic: mode %o, want it kept", m)
	}

	// WriteFileAtomicPerm: exactly the mode asked for, new or existing.
	secret := filepath.Join(dir, "sessions.json")
	if err := pack.WriteFileAtomicPerm(secret, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if m := mode(secret); m != 0o600 {
		t.Errorf("new file via WriteFileAtomicPerm(0600): mode %o", m)
	}
	loose := filepath.Join(dir, "loose.json")
	writeFile(t, loose, "tok") // 0644, and already the content about to be written
	if err := pack.WriteFileAtomicPerm(loose, []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if m := mode(loose); m != 0o600 {
		t.Errorf("existing 644 file via WriteFileAtomicPerm(0600): mode %o, want it tightened even though the content is unchanged", m)
	}
	// ... also when it has to be written in place.
	writeFile(t, loose, "old")
	if err := os.Chmod(loose, 0o644); err != nil {
		t.Fatal(err)
	}
	restore := pack.StubAtomicWrite(func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EBUSY}
	}, nil, nil)
	err := pack.WriteFileAtomicPerm(loose, []byte("tok2"), 0o600)
	restore()
	if err != nil {
		t.Fatal(err)
	}
	if m := mode(loose); m != 0o600 || mustRead(t, loose) != "tok2" {
		t.Errorf("in-place WriteFileAtomicPerm(0600): mode %o, content %q", m, mustRead(t, loose))
	}
}

// TestWriteFileAtomicDirSyncFailureIsAWarning: once the rename has happened
// the data is in place; failing to fsync the directory must not be reported
// as a failed write (`mockly start` treats a failed lock save as fatal).
func TestWriteFileAtomicDirSyncFailureIsAWarning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mockly.lock")
	var warnings []string
	prev := pack.Warning
	pack.Warning = func(msg string) { warnings = append(warnings, msg) }
	defer func() { pack.Warning = prev }()
	defer pack.StubAtomicWrite(nil, nil, func(string) error { return syscall.EIO })()

	if err := pack.WriteFileAtomic(path, []byte("new")); err != nil {
		t.Fatalf("WriteFileAtomic = %v, want success with a warning", err)
	}
	if got := mustRead(t, path); got != "new" {
		t.Fatalf("content = %q", got)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], path) || !strings.Contains(warnings[0], "could not be synced") {
		t.Fatalf("warnings = %q, want one naming the file", warnings)
	}
}

// TestWriteFileAtomicHardLinks pins the documented choice: unchanged content
// is not rewritten at all (so links are never split needlessly), and changed
// content replaces this name only — the other link keeps the old content.
func TestWriteFileAtomicHardLinks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mockly.lock")
	other := filepath.Join(dir, "other-link")
	writeFile(t, path, "same")
	if err := os.Link(path, other); err != nil {
		t.Skipf("SKIPPED: this test needs hard links, which can't be created here (%v); what a write does to a hard-linked file is not covered on this filesystem", err)
	}
	sameFile := func() bool {
		a, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.Stat(other)
		if err != nil {
			t.Fatal(err)
		}
		return os.SameFile(a, b)
	}

	renames := 0
	restore := pack.StubAtomicWrite(func(oldpath, newpath string) error {
		renames++
		return os.Rename(oldpath, newpath)
	}, nil, nil)
	defer restore()
	if err := pack.WriteFileAtomic(path, []byte("same")); err != nil {
		t.Fatal(err)
	}
	if renames != 0 || !sameFile() {
		t.Fatalf("identical content was rewritten (renames=%d, still linked=%v)", renames, sameFile())
	}
	if err := pack.WriteFileAtomic(path, []byte("changed")); err != nil {
		t.Fatal(err)
	}
	if sameFile() || mustRead(t, other) != "same" || mustRead(t, path) != "changed" {
		t.Fatalf("after a change: linked=%v, path=%q, other=%q; want the write to have replaced only this name",
			sameFile(), mustRead(t, path), mustRead(t, other))
	}
}

// TestWriteFileAtomicKeepsThePathAsGiven: errors and warnings name the file
// the way the caller spelled it, not its real path — a directory reached
// through a symlink here, an 8.3 short name (RUNNER~1) on Windows or
// /var → /private/var on macOS.
func TestWriteFileAtomicKeepsThePathAsGiven(t *testing.T) {
	real := t.TempDir()
	linked := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(real, linked); err != nil {
		t.Skipf("SKIPPED: can't create a symlink here: %v", err)
	}
	path := filepath.Join(linked, "mockly.lock")

	var warnings []string
	prev := pack.Warning
	pack.Warning = func(msg string) { warnings = append(warnings, msg) }
	defer func() { pack.Warning = prev }()
	restore := pack.StubAtomicWrite(nil, nil, func(string) error { return syscall.EIO })
	err := pack.WriteFileAtomic(path, []byte("new"))
	restore()
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], path) {
		t.Fatalf("err = %v, warnings = %q; want one warning naming %s", err, warnings, path)
	}
	if got := mustRead(t, filepath.Join(real, "mockly.lock")); got != "new" {
		t.Fatalf("content = %q", got)
	}

	dir := filepath.Join(linked, "sub.lock")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var pathErr *os.PathError
	if err := pack.WriteFileAtomic(dir, []byte("x")); !errors.As(err, &pathErr) || pathErr.Path != dir {
		t.Fatalf("err = %#v, want a *PathError for %s", err, dir)
	}
}
