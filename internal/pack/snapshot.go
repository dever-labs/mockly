package pack

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// A snapshot is a private copy of a verified pack: the files of its tarball,
// extracted into a directory only the current user can enter, that nothing
// else knows about and that is removed when the Installer that made it is
// closed. --frozen-lockfile loads packs from snapshots and never from the
// cache's shared content directories, because a check of those (see
// CachedPack.Verify) says what they held at the moment of the check, not
// what they hold when the config loader gets round to reading them.
//
//	<cache>/snapshots/<id>/<n>-<sha256>/content/...   one pack
//	<cache>/snapshots/<id>.lock                       held while <id> is in use
//
// The lock is what tells a live snapshot directory from one a crashed
// process left behind: leftovers are removed by the next process that makes
// a snapshot.

// SnapshotsRoot is where --frozen-lockfile keeps its private copies of
// packs while they are in use.
func SnapshotsRoot() (string, error) {
	root, err := CacheRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "snapshots"), nil
}

// snapshotHook, if set, is called with the path of the cached tarball a
// snapshot is about to be extracted from. Tests use it to change the cache
// between its verification and its use.
var snapshotHook func(tarballPath string)

// removeLockFile deletes a snapshot's lock file; tests replace it to give
// it Windows' rule that an open file can't be deleted.
var removeLockFile = os.Remove

// snapshotSet is the snapshots of one Installer.
type snapshotSet struct {
	dir  string // <cache>/snapshots/<id>
	lock *FileLock
	n    int
}

// newSnapshotSet claims a fresh snapshot directory, after clearing away the
// ones no live process holds.
func newSnapshotSet() (*snapshotSet, error) {
	root, err := SnapshotsRoot()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil { //nolint:gosec // private by design
		return nil, err
	}
	removeDeadSnapshots(root)
	for try := 0; ; try++ {
		var raw [8]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return nil, err
		}
		dir := filepath.Join(root, hex.EncodeToString(raw[:]))
		// The lock first: from the moment the directory exists, holding its
		// lock is what keeps other processes from clearing it away.
		lock, err := tryLockSnapshot(dir + ".lock")
		if errors.Is(err, ErrLocked) && try < 100 {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("pack: creating a snapshot directory: %w", err)
		}
		os.RemoveAll(dir) //nolint:errcheck,gosec // a dead process's, if anything is there at all
		if err := os.Mkdir(dir, 0o700); err != nil {
			lock.Unlock() //nolint:errcheck,gosec // already failing
			return nil, fmt.Errorf("pack: creating a snapshot directory: %w", err)
		}
		return &snapshotSet{dir: dir, lock: lock}, nil
	}
}

// removeDeadSnapshots deletes every snapshot directory under root whose
// lock nobody holds. Best-effort.
func removeDeadSnapshots(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		id, isLock := strings.CutSuffix(e.Name(), ".lock")
		if !isLock {
			continue
		}
		lockPath := filepath.Join(root, e.Name())
		lock, err := tryLockSnapshot(lockPath)
		if err != nil {
			continue // in use, or already being cleared away
		}
		os.RemoveAll(filepath.Join(root, id))   //nolint:errcheck,gosec // best-effort
		_ = releaseSnapshotLock(lock, lockPath) // best-effort, like the removal
	}
}

// tryLockSnapshot takes the lock on a snapshot's lock file, and makes sure
// the file it locked is still the one at lockPath. Lock files are deleted
// (see releaseSnapshotLock), so a handle opened just before a deletion can
// end up locking a file nobody else will ever open again; such a lock
// protects nothing, and is reported as ErrLocked.
func tryLockSnapshot(lockPath string) (*FileLock, error) {
	lock, err := TryLockFile(lockPath)
	if err != nil {
		return nil, err
	}
	locked, err1 := lock.File().Stat()
	now, err2 := os.Stat(lockPath)
	if err1 != nil || err2 != nil || !os.SameFile(locked, now) {
		lock.Unlock() //nolint:errcheck,gosec // a lock on a deleted file
		return nil, fmt.Errorf("%s: %w", lockPath, ErrLocked)
	}
	return lock, nil
}

// releaseSnapshotLock gives up the lock of a snapshot whose directory has
// been removed, and deletes its lock file. The lock is released (its file
// closed) first: Windows can't delete a file that is still open, and
// deleting it while held would leave a .lock behind for every snapshot
// ever made there. Another process may lock the file between the two
// steps; that is harmless, because nobody needs it any more:
//
//   - a process clearing away dead snapshots finds no directory to remove
//     and deletes the file itself, or has it deleted under it — either
//     way it removes nothing but what was already gone;
//   - a process making a new snapshot never uses an existing name: ids are
//     64 random bits, and tryLockSnapshot refuses a lock on a file that is
//     no longer at its path.
//
// On Windows the deletion fails while any other process has the file open;
// the file is then left for whoever clears away dead snapshots next.
func releaseSnapshotLock(lock *FileLock, lockPath string) error {
	err := lock.Unlock()
	removeLockFile(lockPath) //nolint:errcheck,gosec // best-effort; see above
	return err
}

// add extracts the pack p — whose tarball must have the digest integrity —
// into the set and returns the copy. The digest is computed over the very
// bytes that are extracted, in the same pass: what the copy holds is what
// the lock pins, whatever happens to the cache entry in the meantime.
func (s *snapshotSet) add(p *CachedPack, integrity string) (*CachedPack, error) {
	h, err := integrityHex(integrity)
	if err != nil {
		return nil, err
	}
	s.n++
	dir := filepath.Join(s.dir, strconv.Itoa(s.n)+"-"+h)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	if snapshotHook != nil {
		snapshotHook(p.TarballPath())
	}
	content := filepath.Join(dir, cacheContentDirName)
	info, err := extractArchive(p.TarballPath(), content, false)
	if err != nil {
		return nil, fmt.Errorf("cached %s: %w", TarballName, err)
	}
	if info.Integrity() != integrity {
		return nil, fmt.Errorf("cached %s: %w", TarballName, &IntegrityError{Want: integrity, Got: info.Integrity()})
	}
	return &CachedPack{Dir: content, Manifest: info.Manifest, integrity: integrity, tarball: p.TarballPath()}, nil
}

// close removes the set's directory and gives up its lock.
func (s *snapshotSet) close() error {
	err := os.RemoveAll(s.dir)
	if uerr := releaseSnapshotLock(s.lock, s.dir+".lock"); err == nil {
		err = uerr
	}
	return err
}
