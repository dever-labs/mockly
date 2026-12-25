//go:build linux || darwin || freebsd

package registry

import "syscall"

// diskSpace returns the bytes available to this process and the size of the
// filesystem holding dir.
func diskSpace(dir string) (free, total uint64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, false
	}
	bsize := uint64(st.Bsize)                                 //nolint:gosec,unconvert // the field's type differs per platform
	return uint64(st.Bavail) * bsize, st.Blocks * bsize, true //nolint:gosec,unconvert // as above
}
