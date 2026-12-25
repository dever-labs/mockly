package pack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// ErrLocked is returned by TryLockFile when another process holds the lock.
var ErrLocked = errors.New("locked by another process")

// FileLock is an exclusive advisory lock held on a lock file (flock on Unix).
// The kernel releases it when the process exits, however it exits, so a
// crashed holder never leaves a stale lock behind. On platforms without
// flock (Windows) taking the lock always succeeds and excludes nothing.
type FileLock struct {
	f *os.File
}

// TryLockFile takes the lock on path, creating the file (0600) if need be,
// and returns ErrLocked (wrapped) at once if another process holds it. The
// lock file is never deleted: unlinking it would let two processes each lock
// a different file of the same name.
func TryLockFile(path string) (*FileLock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // the caller's own lock file
	if err != nil {
		return nil, err
	}
	if err := flockExclusive(f); err != nil {
		f.Close() //nolint:errcheck,gosec // already failing
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &FileLock{f: f}, nil
}

// AcquireFileLock is TryLockFile retried until it succeeds or ctx is done.
func AcquireFileLock(ctx context.Context, path string) (*FileLock, error) {
	for {
		l, err := TryLockFile(path)
		if !errors.Is(err, ErrLocked) {
			return l, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for the lock on %s: %w", path, ctx.Err())
		case <-time.After(25 * time.Millisecond):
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
	err := l.f.Close() // closing the descriptor drops the flock
	l.f = nil
	return err
}
