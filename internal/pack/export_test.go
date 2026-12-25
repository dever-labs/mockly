package pack

import "os"

// ReadArchiveWithLimits is ReadArchive with test-sized limits, so the size and
// entry-count bounds can be exercised without building a 256 MiB archive.
func ReadArchiveWithLimits(tarball []byte, unpackedBytes int64, entries int) (*Archive, error) {
	return readArchive(tarball, archiveLimits{unpackedBytes: unpackedBytes, entries: entries})
}

// CanonicalHost exposes the host normalisation credentials are keyed by.
var CanonicalHost = canonicalHost

// StubAtomicWrite replaces the rename / temp-file / directory-sync steps of
// WriteFileAtomic (nil keeps the real one) and returns a function restoring
// them, so tests can reproduce the failures of a bind-mounted file or a
// read-only directory.
func StubAtomicWrite(rename func(oldpath, newpath string) error, createTemp func(dir, pattern string) (*os.File, error), sync func(dir string) error) (restore func()) {
	r, c, s := osRename, osCreateTemp, syncDirFn
	if rename != nil {
		osRename = rename
	}
	if createTemp != nil {
		osCreateTemp = createTemp
	}
	if sync != nil {
		syncDirFn = sync
	}
	return func() { osRename, osCreateTemp, syncDirFn = r, c, s }
}
