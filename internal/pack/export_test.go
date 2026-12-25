package pack

import (
	"bytes"
	"context"
	"io"
	"os"
	"time"
)

// Unexported helpers the external tests exercise directly.
var ProtocolShapeError = protocolShapeError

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

// Archive is the validated content of a pack.tar.gz, held in memory.
type Archive struct {
	Manifest *Manifest
	Info     *Info
	// Files maps each bundled source file (slash-separated, relative) to its
	// bytes. It excludes manifest.json, info.json and CHECKSUMS.sha256.
	Files map[string][]byte
	// Checksums is the bundled CHECKSUMS.sha256, already verified against
	// Files.
	Checksums []byte
}

// ReadArchive validates a pack.tar.gz held in memory (see InspectArchive for
// the rules) and returns all of its files, in memory too. It is test-only on
// purpose: production code inspects and extracts archives as streams.
func ReadArchive(tarball []byte) (*Archive, error) {
	return readArchive(tarball, defaultArchiveLimits)
}

func readArchive(tarball []byte, limits archiveLimits) (*Archive, error) {
	files := map[string][]byte{}
	info, err := walkArchive(bytes.NewReader(tarball), limits, func(name string, _ int64, body io.Reader) error {
		if _, isMetadata := metadataLimit(name); isMetadata {
			return nil
		}
		data, err := io.ReadAll(body)
		files[name] = data
		return err
	})
	if err != nil {
		return nil, err
	}
	return &Archive{Manifest: info.Manifest, Info: info.Info, Files: files, Checksums: info.Checksums}, nil
}

// PathsOverlap reports whether the merge treats two HTTP mock paths — each a
// path prefix, a path pattern and a path_regex, as on config.HTTPRequest — as
// able to answer the same request, with the example it would name.
func PathsOverlap(aPrefix, aPattern, aRegex, bPrefix, bPattern, bRegex string) (bool, string) {
	return pathClaim("http", 1, "a", aPrefix, aPattern, aRegex).overlap(pathClaim("http", 1, "b", bPrefix, bPattern, bRegex))
}

// SetMaxBuiltTarballBytes lowers the tarball size limit Build enforces and
// returns a function restoring it, so the limit can be hit without building
// a 64 MiB pack.
func SetMaxBuiltTarballBytes(n int64) (restore func()) {
	old := maxBuiltTarballBytes
	maxBuiltTarballBytes = n
	return func() { maxBuiltTarballBytes = old }
}

// SetCredentialHelperTimeout changes the cap on one credential-helper run
// and returns a function restoring it.
func SetCredentialHelperTimeout(d time.Duration) (restore func()) {
	old := credentialHelperTimeout
	credentialHelperTimeout = d
	return func() { credentialHelperTimeout = old }
}

// CredentialHelperTimeout is the cap on one credential-helper run.
func CredentialHelperTimeout() time.Duration { return credentialHelperTimeout }
