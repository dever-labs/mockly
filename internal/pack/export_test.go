package pack

import (
	"context"
	"io"
	"os"
)

// ReadArchiveWithLimits is ReadArchive with test-sized limits, so the size and
// entry-count bounds can be exercised without building a 256 MiB archive.
func ReadArchiveWithLimits(tarball []byte, unpackedBytes int64, entries int) (*Archive, error) {
	return readArchive(tarball, archiveLimits{tarballBytes: MaxTarballBytes, unpackedBytes: unpackedBytes, entries: entries})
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

// InspectArchiveWithLimits is InspectArchive with test-sized limits.
func InspectArchiveWithLimits(r io.Reader, tarballBytes, unpackedBytes int64, entries int) (*ArchiveInfo, error) {
	return walkArchive(r, archiveLimits{tarballBytes: tarballBytes, unpackedBytes: unpackedBytes, entries: entries}, nil)
}

// CheckPackPath exposes the pack file-name rules.
var CheckPackPath = checkPackPath

// CheckBundledManifest exposes the served-vs-bundled manifest comparison.
var CheckBundledManifest = checkBundledManifest

// SameOrigin exposes the redirect origin comparison.
var SameOrigin = sameOrigin

// GuardedUpload wraps a request body the way the client does for an upload:
// subject to its idle timeout and minimum rate, cancelling through cancel.
func GuardedUpload(c *Client, cancel context.CancelCauseFunc, body io.ReadCloser) io.ReadCloser {
	return c.newTransferGuard(cancel).upload(body)
}

// MinRateFromEnv exposes the parsing of $MOCKLY_REGISTRY_MIN_RATE.
var MinRateFromEnv = minRateFromEnv
