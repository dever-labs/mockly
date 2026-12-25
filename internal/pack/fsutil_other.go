//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package pack

import (
	"os"
	"path/filepath"
	"sync"
)

// statOwner reports that files have no uid/gid owner on this platform.
func statOwner(os.FileInfo) (uid, gid int, ok bool) { return 0, 0, false }

// hardLinks reports that link counts are not available on this platform.
func hardLinks(os.FileInfo) (n uint64, ok bool) { return 0, false }

// writeTargetLocks serialises writers of one file within this process.
var writeTargetLocks sync.Map // path -> *sync.Mutex

// lockWriteTarget takes the write lock of the file at target. Without flock
// the lock only excludes other writers in this process: locking the file
// itself with LockFileEx would make it unreadable to everybody else for the
// duration, and would stop it being replaced by rename.
func lockWriteTarget(target string) (unlock func()) {
	key := filepath.Clean(target)
	if abs, err := filepath.Abs(target); err == nil {
		key = abs
	}
	mu, _ := writeTargetLocks.LoadOrStore(key, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}
