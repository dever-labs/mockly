//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package pack

import (
	"errors"
	"os"
	"syscall"
)

// flockExclusive takes an exclusive flock on f without blocking, returning
// ErrLocked if another open file description holds it.
func flockExclusive(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) //nolint:gosec // a file descriptor fits an int
		switch {
		case err == nil:
			return nil
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			return ErrLocked
		default:
			return err
		}
	}
}
