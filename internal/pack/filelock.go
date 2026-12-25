package pack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ErrLocked is returned by TryLockFile when the lock is held — by another
// process, or elsewhere in this one.
var ErrLocked = errors.New("locked by another process")

// FileLock is an exclusive advisory lock held on a lock file: flock on Unix,
// LockFileEx on Windows. The kernel releases it when the process exits,
// however it exits, so a crashed holder never leaves a stale lock behind.
// It also excludes other holders within the same process, on every
// platform; on platforms with neither primitive that is all it does.
type FileLock struct {
	f   *os.File
	key string
}

// heldLocks is the set of lock files this process holds, by absolute path.
// The OS primitives already keep two handles in one process apart where they
// exist; this makes that true everywhere.
var heldLocks sync.Map

// TryLockFile takes the lock on path, creating the file (0600) if need be,
// and returns ErrLocked (wrapped) at once if it is held. The lock file is
// never deleted: unlinking it would let two processes each lock a different
// file of the same name.
func TryLockFile(path string) (*FileLock, error) {
	key := filepath.Clean(path)
	if abs, err := filepath.Abs(path); err == nil {
		key = abs
	}
	if _, held := heldLocks.LoadOrStore(key, true); held {
		return nil, fmt.Errorf("%s: %w", path, ErrLocked)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // the caller's own lock file
	if err != nil {
		heldLocks.Delete(key)
		return nil, err
	}
	if err := flockExclusive(f); err != nil {
		f.Close() //nolint:errcheck,gosec // already failing
		heldLocks.Delete(key)
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &FileLock{f: f, key: key}, nil
}

// AcquireFileLock is TryLockFile retried until it succeeds or ctx is done.
func AcquireFileLock(ctx context.Context, path string) (*FileLock, error) {
	wait := time.Millisecond
	for {
		l, err := TryLockFile(path)
		if !errors.Is(err, ErrLocked) {
			return l, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for the lock on %s: %w", path, context.Cause(ctx))
		case <-time.After(wait):
		}
		if wait < 25*time.Millisecond {
			wait *= 2
		}
	}
}

// File is the open lock file, e.g. to record the holder's pid in it.
func (l *FileLock) File() *os.File { return l.f }

// Unlock releases the lock.
func (l *FileLock) Unlock() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := l.f.Close() // closing the descriptor drops the OS lock
	l.f = nil
	heldLocks.Delete(l.key)
	return err
}
