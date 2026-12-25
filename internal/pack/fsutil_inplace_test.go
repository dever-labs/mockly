package pack_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// forceInPlace makes the rename route fail the way a single-file bind mount
// makes it fail, so writes take the in-place route.
func forceInPlace(t *testing.T) {
	t.Helper()
	t.Cleanup(pack.StubAtomicWrite(func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EBUSY}
	}, nil, nil))
}

// TestWriteInPlaceFailureLeavesThePreviousContent is the regression test for
// the in-place route truncating the file before writing it: with mockly.lock
// bind-mounted from a full filesystem, the valid 5188-byte lock became 8192
// bytes of partial new content. The write now goes over the old content, and
// one that fails halfway is undone.
func TestWriteInPlaceFailureLeavesThePreviousContent(t *testing.T) {
	old := strings.Repeat("old lock content\n", 300)
	for name, replacement := range map[string]string{
		"longer":  strings.Repeat("NEW AND MUCH LONGER LOCK\n", 400),
		"shorter": strings.Repeat("new\n", 50),
		"empty":   "",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "mockly.lock")
			writeFile(t, path, old)
			forceInPlace(t)
			defer pack.StubInPlaceWrite(func(f *os.File, data []byte) (int, error) {
				// Nothing has been destroyed before the new content arrives.
				if fi, err := f.Stat(); err != nil || fi.Size() != int64(len(old)) {
					t.Errorf("at the time of the write the file is %d bytes (%v), want the %d of the old content: it was truncated first", fi.Size(), err, len(old))
				}
				// Half goes in — over the old content and, when it is
				// longer, past its end — and then the disk is full.
				n, err := f.WriteAt(data[:len(data)/2], 0)
				if err != nil {
					return n, err
				}
				if len(data) > len(old) {
					if _, err := f.WriteAt([]byte("partial tail"), int64(len(old))); err != nil {
						return n, err
					}
				}
				return n, &os.PathError{Op: "write", Path: f.Name(), Err: syscall.ENOSPC}
			})()

			err := pack.WriteFileAtomic(path, []byte(replacement))
			if !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("err = %v, want ENOSPC", err)
			}
			if !strings.Contains(err.Error(), "its previous content was put back, nothing was changed") {
				t.Errorf("err = %v, want it to say the previous content was put back", err)
			}
			if got := mustRead(t, path); got != old {
				t.Fatalf("after the failed write the file holds %d bytes starting %.40q; want the previous content (%d bytes) intact", len(got), got, len(old))
			}
		})
	}

	t.Run("short write without an error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mockly.lock")
		writeFile(t, path, old)
		forceInPlace(t)
		defer pack.StubInPlaceWrite(func(f *os.File, data []byte) (int, error) {
			return f.WriteAt(data[:3], 0)
		})()
		if err := pack.WriteFileAtomic(path, []byte("replacement")); err == nil || !strings.Contains(err.Error(), "short write") {
			t.Fatalf("err = %v, want a short write reported", err)
		}
		if got := mustRead(t, path); got != old {
			t.Fatal("a short write left the file changed")
		}
	})

	t.Run("restoring fails too", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mockly.lock")
		writeFile(t, path, old)
		forceInPlace(t)
		defer pack.StubInPlaceWrite(func(f *os.File, data []byte) (int, error) {
			n, _ := f.WriteAt(data[:len(data)/2], 0)
			f.Close() //nolint:errcheck,gosec // so that nothing more can be written through it
			return n, &os.PathError{Op: "write", Path: f.Name(), Err: syscall.EIO}
		})()
		err := pack.WriteFileAtomic(path, []byte(strings.Repeat("N", 100)))
		if !errors.Is(err, syscall.EIO) || !strings.Contains(err.Error(), "the file is damaged") || !strings.Contains(err.Error(), "restore it from version control") {
			t.Fatalf("err = %v, want it to say the file is damaged and what to do", err)
		}
	})
}

// TestWriteInPlaceSuccessReplacesContentOfAnyLength: written over, then cut
// to length.
func TestWriteInPlaceSuccessReplacesContentOfAnyLength(t *testing.T) {
	for _, tc := range []struct{ old, replacement string }{
		{"short", strings.Repeat("long", 5000)},
		{strings.Repeat("long", 5000), "short"},
		{"same length", "SAME LENGTH"},
		{"something", ""},
	} {
		path := filepath.Join(t.TempDir(), "f")
		writeFile(t, path, tc.old)
		forceInPlace(t)
		if err := pack.WriteFileAtomic(path, []byte(tc.replacement)); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, path); got != tc.replacement {
			t.Errorf("%d bytes over %d: got %d bytes", len(tc.replacement), len(tc.old), len(got))
		}
	}
}

// TestWriteFileAtomicConcurrentWritersNeverInterleave is the regression test
// for concurrent writers on the in-place route mixing their content (63
// mixed files in 3000 rounds, and no error): whatever route each writer
// takes, the file ends up holding exactly one writer's content.
func TestWriteFileAtomicConcurrentWritersNeverInterleave(t *testing.T) {
	const writers = 8
	contents := make([]string, writers)
	for i := range contents {
		contents[i] = strings.Repeat(fmt.Sprintf("writer %d line\n", i), 200+100*i)
	}
	valid := func(got string) bool {
		for _, c := range contents {
			if got == c {
				return true
			}
		}
		return false
	}
	for name, route := range map[string]func(i, round int) bool{ // true: this writer goes in place
		"all in place":  func(i, round int) bool { return true },
		"all by rename": func(i, round int) bool { return false },
		"mixed":         func(i, round int) bool { return (i+round)%2 == 0 },
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mockly.lock")
			writeFile(t, path, contents[0])
			// The write is slowed down so that unsynchronised writers would
			// be certain to overlap.
			defer pack.StubInPlaceWrite(func(f *os.File, data []byte) (int, error) {
				half := len(data) / 2
				if _, err := f.WriteAt(data[:half], 0); err != nil {
					return 0, err
				}
				runtime.Gosched()
				time.Sleep(200 * time.Microsecond)
				n, err := f.WriteAt(data[half:], int64(half))
				return half + n, err
			})()
			var inPlace sync.Map // goroutine-agnostic: decided per rename by temp name
			defer pack.StubAtomicWrite(func(oldpath, newpath string) error {
				if _, ok := inPlace.LoadAndDelete(newpath); ok {
					return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EBUSY}
				}
				return os.Rename(oldpath, newpath)
			}, nil, nil)()

			rounds := 60
			if testing.Short() {
				rounds = 10
			}
			for round := 0; round < rounds; round++ {
				var wg sync.WaitGroup
				errs := make([]error, writers)
				for i := 0; i < writers; i++ {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						if route(i, round) {
							inPlace.Store(path, true)
						}
						errs[i] = pack.WriteFileAtomic(path, []byte(contents[i]))
					}(i)
				}
				wg.Wait()
				for i, err := range errs {
					if err != nil {
						t.Fatalf("round %d, writer %d: %v", round, i, err)
					}
				}
				if got := mustRead(t, path); !valid(got) {
					t.Fatalf("round %d: the file holds %d bytes that are no writer's content (starts %.30q, ends %.30q)", round, len(got), got, got[max(0, len(got)-30):])
				}
			}
		})
	}
}

// TestWriteFileAtomicRefusesNonRegularTargets: a directory, a device or a
// pipe at the path is an error at once — it is neither replaced by a file
// nor "written to" (a pipe would block for ever; /dev/null fails on the
// truncate with EINVAL after swallowing the content).
func TestWriteFileAtomicRefusesNonRegularTargets(t *testing.T) {
	check := func(t *testing.T, path, kind string) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- pack.WriteFileAtomic(path, []byte("content")) }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "it is "+kind+", not a regular file; refusing to write to it") {
				t.Fatalf("err = %v, want a refusal naming %s", err, kind)
			}
			var pathErr *os.PathError
			if !errors.As(err, &pathErr) || pathErr.Path != path {
				t.Errorf("err = %#v, want a *PathError for %s", err, path)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("writing to %s (%s) blocks", path, kind)
		}
	}
	t.Run("directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "mockly.lock")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		check(t, dir, "a directory")
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			t.Fatal("the directory was replaced")
		}
		if err := pack.WriteFileAtomicPerm(dir, []byte("x"), 0o600); err == nil {
			t.Fatal("WriteFileAtomicPerm wrote to a directory")
		}
	})
	t.Run("device", func(t *testing.T) {
		if fi, err := os.Stat(os.DevNull); err != nil || fi.Mode()&os.ModeDevice == 0 {
			t.Skipf("SKIPPED: %s is not a device file on this platform (%v); the refusal of devices is not covered here, that of directories is", os.DevNull, err)
		}
		check(t, os.DevNull, "a device")
	})
	t.Run("through a symlink", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "d"), 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "mockly.lock")
		symlink(t, "d", link)
		err := pack.WriteFileAtomic(link, []byte("content"))
		if err == nil || !strings.Contains(err.Error(), "a directory, not a regular file") {
			t.Fatalf("err = %v", err)
		}
	})
}

// TestWriteFileAtomicNeverFallsBackOnAFailedWrite: a failure while writing
// the temp file (a full disk) is a genuine failure whatever its errno;
// answering it with an in-place write would destroy the file it could not
// replace.
func TestWriteFileAtomicNeverFallsBackOnAFailedWrite(t *testing.T) {
	for _, existing := range []bool{true, false} {
		dir := t.TempDir()
		path := filepath.Join(dir, "mockly.lock")
		if existing {
			writeFile(t, path, "old")
		}
		restore := pack.StubAtomicWrite(nil, func(dir, pattern string) (*os.File, error) {
			f, err := os.CreateTemp(dir, pattern)
			if err != nil {
				return nil, err
			}
			f.Close() //nolint:errcheck,gosec // reopened read-only: every write to it fails with a permission-like error
			return os.Open(f.Name())
		}, nil)
		err := pack.WriteFileAtomic(path, []byte("new"))
		restore()
		if err == nil {
			t.Fatalf("existing=%v: the write succeeded although the temp file could not be written", existing)
		}
		if strings.Contains(err.Error(), "in place") {
			t.Errorf("existing=%v: err = %v: an in-place write was attempted", existing, err)
		}
		if existing && mustRead(t, path) != "old" {
			t.Fatalf("the file was changed: %q", mustRead(t, path))
		}
		if existing {
			noTempsLeft(t, dir, "mockly.lock")
		} else {
			noTempsLeft(t, dir)
		}
	}
}

// TestWriteFileAtomicNeverFallsBackOnAFailedTempWrite: the same with the
// errnos that do send a failed create or rename to the in-place route
// (permission, read-only filesystem, busy, cross-device): from the write of
// the temp file they are still a genuine failure, reported as it is.
func TestWriteFileAtomicNeverFallsBackOnAFailedTempWrite(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EPERM, syscall.EACCES, syscall.EROFS, syscall.EBUSY, syscall.EXDEV, syscall.ENOSPC} {
		dir := t.TempDir()
		path := filepath.Join(dir, "mockly.lock")
		writeFile(t, path, "old")
		restore := pack.StubTempWrite(func(f *os.File, data []byte) (int, error) {
			return 0, &os.PathError{Op: "write", Path: f.Name(), Err: errno}
		})
		err := pack.WriteFileAtomic(path, []byte("new"))
		restore()
		if err == nil || !errors.Is(err, errno) {
			t.Fatalf("%v: err = %v, want the write's own error", errno, err)
		}
		if strings.Contains(err.Error(), "in place") {
			t.Errorf("%v: err = %v: an in-place write was attempted", errno, err)
		}
		if got := mustRead(t, path); got != "old" {
			t.Fatalf("%v: the file was changed: %q", errno, got)
		}
		noTempsLeft(t, dir, "mockly.lock")
	}
}
