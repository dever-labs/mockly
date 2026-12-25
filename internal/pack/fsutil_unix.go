//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pack

import (
	"errors"
	"os"
	"syscall"
)

// statOwner returns the uid and gid of the file fi describes.
func statOwner(fi os.FileInfo) (uid, gid int, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

// hardLinks returns the number of names the file fi describes has.
func hardLinks(fi os.FileInfo) (n uint64, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Nlink), true //nolint:unconvert // the field's type differs between platforms
}

// lockWriteTarget takes the write lock of the file at target — an exclusive
// flock on the file itself — waiting for whoever holds it, and returns the
// function releasing it. The file is the lock (rather than a lock file next
// to it) because that is the one thing every writer of it shares: it works
// in a directory that can't be written to, and for a file bind-mounted into
// several containers, where a sibling lock file would be a different file in
// each.
//
// A writer that replaces the file by rename leaves later writers holding
// the lock of an inode that is no longer at the path; so after getting the
// lock, the path is checked to still be that file, and the lock taken again
// if it is not.
//
// Nothing to lock is not an error: a file that does not exist yet (two
// writers creating it both rename a complete file into place), one that
// can't be opened, or a filesystem without flock.
func lockWriteTarget(target string) (unlock func()) {
	none := func() {}
	for {
		// O_NONBLOCK: should a pipe have been put at the path since it was
		// checked, opening it must not wait for a writer.
		f, err := os.OpenFile(target, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // the caller's own file
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			f, err = os.OpenFile(target, os.O_WRONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // the caller's own file
		}
		if err != nil {
			return none
		}
		for {
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX) //nolint:gosec // a file descriptor fits an int
			if !errors.Is(err, syscall.EINTR) {
				break
			}
		}
		if err != nil {
			f.Close() //nolint:errcheck,gosec // nothing was locked
			return none
		}
		locked, err1 := f.Stat()
		now, err2 := os.Stat(target)
		if err1 == nil && err2 == nil && os.SameFile(locked, now) {
			return func() { f.Close() } //nolint:errcheck,gosec // closing drops the lock
		}
		f.Close() //nolint:errcheck,gosec // the lock of a file that is no longer there
		if err2 != nil {
			return none
		}
	}
}
