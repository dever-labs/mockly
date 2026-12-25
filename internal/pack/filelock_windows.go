//go:build windows

package pack

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

var procLockFileEx = syscall.NewLazyDLL("kernel32.dll").NewProc("LockFileEx")

const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002

	errorLockViolation syscall.Errno = 33
	errorIOPending     syscall.Errno = 997
)

// flockExclusive takes an exclusive LockFileEx lock on the first byte of f
// without blocking, returning ErrLocked if another handle holds it. The
// lock is released when the handle is closed.
func flockExclusive(f *os.File) error {
	var overlapped syscall.Overlapped
	r, _, err := procLockFileEx.Call(
		f.Fd(),
		uintptr(lockfileExclusiveLock|lockfileFailImmediately),
		0,
		1, 0, // lock one byte
		uintptr(unsafe.Pointer(&overlapped)),
	)
	if r != 0 {
		return nil
	}
	if errors.Is(err, errorLockViolation) || errors.Is(err, errorIOPending) {
		return ErrLocked
	}
	return err
}
