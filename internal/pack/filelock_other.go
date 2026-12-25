//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly || windows)

package pack

import "os"

// flockExclusive is a no-op where neither flock nor LockFileEx is available:
// FileLock still keeps holders within one process apart, but two processes
// are not coordinated.
func flockExclusive(*os.File) error { return nil }
