//go:build !(linux || darwin || freebsd)

package registry

// diskSpace reports ok=false where free space can't be measured: the
// min_free_bytes check and the free/total gauges are then not available.
func diskSpace(string) (free, total uint64, ok bool) { return 0, 0, false }
