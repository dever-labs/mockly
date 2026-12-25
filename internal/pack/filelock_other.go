//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package pack

import "os"

// flockExclusive is a no-op where flock isn't available: callers still
// serialise within the process, but two processes are not kept apart.
func flockExclusive(*os.File) error { return nil }
