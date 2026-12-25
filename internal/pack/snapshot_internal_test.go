package pack

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// failRemovalOf makes removeSnapshotDir fail for dir, as removing a
// directory does on Windows while a file in it is open, until the returned
// function is called; it then removes for real.
func failRemovalOf(t *testing.T, dir string) (unblock func()) {
	t.Helper()
	blocked := true
	removeSnapshotDir = func(p string) error {
		if blocked && filepath.Clean(p) == filepath.Clean(dir) {
			return &os.PathError{Op: "remove", Path: p, Err: errors.New("the process cannot access the file because it is being used by another process")}
		}
		return os.RemoveAll(p)
	}
	t.Cleanup(func() { removeSnapshotDir = os.RemoveAll })
	return func() { blocked = false }
}

func exists(t *testing.T, p string) bool {
	t.Helper()
	_, err := os.Lstat(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// TestSnapshotThatCantBeRemovedKeepsItsLockFile: a snapshot directory that
// close fails to remove keeps its lock file (unlocked), so the next process
// to make a snapshot finds it dead and removes the directory and the lock
// file both. Deleting the lock file anyway left a directory no clean-up
// pass ever looked at again.
func TestSnapshotThatCantBeRemovedKeepsItsLockFile(t *testing.T) {
	t.Setenv(cacheDirEnv, t.TempDir())
	s, err := newSnapshotSet()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.dir, "1-x", "content"), 0o700); err != nil {
		t.Fatal(err)
	}
	unblock := failRemovalOf(t, s.dir)
	if err := s.close(); err == nil {
		t.Fatal("close reported no error for a directory it could not remove")
	}
	if !exists(t, s.dir) || !exists(t, s.dir+".lock") {
		t.Fatalf("after a failed removal: dir %v, lock file %v; want both kept", exists(t, s.dir), exists(t, s.dir+".lock"))
	}

	// A pass while the directory still can't be removed keeps the lock file
	// too, for the pass after it.
	s2, err := newSnapshotSet()
	if err != nil {
		t.Fatal(err)
	}
	if err := s2.close(); err != nil {
		t.Fatal(err)
	}
	if !exists(t, s.dir) || !exists(t, s.dir+".lock") {
		t.Fatalf("after a clean-up pass that failed: dir %v, lock file %v; want both kept", exists(t, s.dir), exists(t, s.dir+".lock"))
	}

	unblock()
	s3, err := newSnapshotSet() // clears away dead snapshots first
	if err != nil {
		t.Fatal(err)
	}
	defer s3.close() //nolint:errcheck
	if exists(t, s.dir) || exists(t, s.dir+".lock") {
		t.Fatalf("after the obstacle went: dir %v, lock file %v; want both removed", exists(t, s.dir), exists(t, s.dir+".lock"))
	}
}

// TestLockLessSnapshotDirectoriesAreRemovedOnceOld: a snapshot directory
// with no lock file is dead (the lock file is made before the directory and
// deleted after it), so clean-up removes it once it is an hour old, and
// leaves a younger one, and one whose lock is held, alone.
func TestLockLessSnapshotDirectoriesAreRemovedOnceOld(t *testing.T) {
	t.Setenv(cacheDirEnv, t.TempDir())
	root, err := SnapshotsRoot()
	if err != nil {
		t.Fatal(err)
	}
	old, young, held := filepath.Join(root, "00000000000000a1"), filepath.Join(root, "00000000000000a2"), filepath.Join(root, "00000000000000a3")
	for _, dir := range []string{old, young, held} {
		if err := os.MkdirAll(filepath.Join(dir, "1-x", "content"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := TryLockFile(held + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Unlock() //nolint:errcheck
	long := time.Now().Add(-lockLessSnapshotAge - time.Minute)
	for _, dir := range []string{old, held} {
		if err := os.Chtimes(dir, long, long); err != nil {
			t.Fatal(err)
		}
	}
	recent := time.Now().Add(-lockLessSnapshotAge + time.Minute)
	if err := os.Chtimes(young, recent, recent); err != nil {
		t.Fatal(err)
	}

	s, err := newSnapshotSet()
	if err != nil {
		t.Fatal(err)
	}
	defer s.close() //nolint:errcheck
	if exists(t, old) {
		t.Error("an old snapshot directory without a lock file was kept")
	}
	if !exists(t, young) {
		t.Error("a snapshot directory without a lock file, younger than the margin, was removed")
	}
	if !exists(t, held) || !exists(t, held+".lock") {
		t.Error("a snapshot whose lock is held was removed")
	}
	if !exists(t, s.dir) {
		t.Error("the new snapshot's own directory is gone")
	}
}

// TestTryLockSnapshotRefusesALockOnAReplacedFile: a lock taken on a lock
// file that, by the time it is held, is no longer the file at its path
// (deleted by its releasing owner and made again by someone else) protects
// nothing, and is reported as ErrLocked.
func TestTryLockSnapshotRefusesALockOnAReplacedFile(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "0000000000000001.lock")
	var replaceErr error
	snapshotLockedHook = func(p string) {
		// Rename a fresh file over it: the old one stays open (and locked)
		// here, wherever the platform lets an open file be replaced.
		fresh := p + ".new"
		if replaceErr = os.WriteFile(fresh, nil, 0o600); replaceErr == nil {
			replaceErr = os.Rename(fresh, p)
		}
	}
	defer func() { snapshotLockedHook = nil }()
	lock, err := tryLockSnapshot(lockPath)
	if replaceErr != nil {
		lock.Unlock() //nolint:errcheck
		t.Skipf("SKIPPED: an open lock file can't be replaced here: %v", replaceErr)
	}
	if err == nil {
		lock.Unlock() //nolint:errcheck
		t.Fatal("tryLockSnapshot returned a lock on a file that is no longer at its path")
	}
	if !errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), lockPath) {
		t.Fatalf("err = %v, want ErrLocked naming the lock file", err)
	}
	snapshotLockedHook = nil
	// Not replaced: the lock is had.
	lock, err = tryLockSnapshot(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	lock.Unlock() //nolint:errcheck
}
