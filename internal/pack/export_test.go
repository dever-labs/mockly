package pack

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Unexported helpers the external tests exercise directly.
var ProtocolShapeError = protocolShapeError

// ReadArchiveWithLimits is ReadArchive with test-sized limits, so the size and
// entry-count bounds can be exercised without building a 256 MiB archive.
func ReadArchiveWithLimits(tarball []byte, unpackedBytes int64, entries int) (*Archive, error) {
	return readArchive(tarball, archiveLimits{tarballBytes: MaxTarballBytes, unpackedBytes: unpackedBytes, entries: entries, headerBytes: maxTarHeaderBytes})
}

// CanonicalHost exposes the host normalisation credentials are keyed by.
var CanonicalHost = canonicalHost

// StubAtomicWrite replaces the rename / temp-file / directory-sync steps of
// WriteFileAtomic (nil keeps the real one) and returns a function restoring
// them, so tests can reproduce the failures of a bind-mounted file or a
// read-only directory.
func StubAtomicWrite(rename func(oldpath, newpath string) error, createTemp func(dir, pattern string) (*os.File, error), sync func(dir string) error) (restore func()) {
	r, c, cu, s := osRename, osCreateTemp, osCreateTempUmask, syncDirFn
	if rename != nil {
		osRename = rename
	}
	if createTemp != nil {
		osCreateTemp, osCreateTempUmask = createTemp, createTemp
	}
	if sync != nil {
		syncDirFn = sync
	}
	return func() { osRename, osCreateTemp, osCreateTempUmask, syncDirFn = r, c, cu, s }
}

// StubInPlaceWrite replaces the write of an in-place overwrite and returns a
// function restoring it, so tests can make it fail halfway the way a full
// filesystem does.
func StubInPlaceWrite(write func(f *os.File, data []byte) (int, error)) (restore func()) {
	w := inPlaceWrite
	inPlaceWrite = write
	return func() { inPlaceWrite = w }
}

// StubTempWrite replaces the write of the atomic route's temp file and
// returns a function restoring it, so a test can make it fail with any
// errno.
func StubTempWrite(write func(f *os.File, data []byte) (int, error)) (restore func()) {
	w := tempWrite
	tempWrite = write
	return func() { tempWrite = w }
}

// StubOwnership replaces how file owners are read, who the current user is
// and how a file is given away (nil keeps the real one), and returns a
// function restoring them — for the paths that otherwise take two users.
func StubOwnership(owner func(fi os.FileInfo) (uid, gid int, ok bool), uid func() int, chown func(name string, uid, gid int) error) (restore func()) {
	o, u, c := fileOwner, currentUID, osChown
	if owner != nil {
		fileOwner = owner
	}
	if uid != nil {
		currentUID = uid
	}
	if chown != nil {
		osChown = chown
	}
	return func() { fileOwner, currentUID, osChown = o, u, c }
}

// LockWriteTarget takes the lock WriteFileAtomic holds while it writes path.
var LockWriteTarget = lockWriteTarget

// InspectArchiveWithLimits is InspectArchive with test-sized limits.
func InspectArchiveWithLimits(r io.Reader, tarballBytes, unpackedBytes int64, entries int) (*ArchiveInfo, error) {
	return walkArchive(r, archiveLimits{tarballBytes: tarballBytes, unpackedBytes: unpackedBytes, entries: entries, headerBytes: maxTarHeaderBytes}, nil)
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

// The strict readers of the three JSON documents, and the limits they apply.
var (
	ParseManifest = parseManifest
	ParseInfo     = parseInfo
	ParseIndex    = parseIndex
)

const (
	MaxManifestBytes      = maxManifestBytes
	MaxInfoBytes          = maxInfoBytes
	MaxIndexBytes         = maxIndexBytes
	MaxChecksumsBytes     = maxChecksumsBytes
	MaxInfoMocks          = maxInfoMocks
	MaxIndexVersions      = maxIndexVersions
	MaxFootprintEndpoints = maxFootprintEndpoints
	MaxFootprintSurfaces  = maxFootprintSurfaces
	MaxJSONDepth          = maxJSONDepth
	MaxJSONObjectKeys     = maxJSONObjectKeys
	MaxTarHeaderBytes     = maxTarHeaderBytes
	MaxTarTrailerBytes    = maxTarTrailerBytes
)

// JSONEscapedLen exposes the size estimate for a string about to be
// marshalled.
var JSONEscapedLen = jsonEscapedLen

// InspectArchiveWithHeaderLimit is InspectArchive with the given allowance
// for extended tar headers.
func InspectArchiveWithHeaderLimit(r io.Reader, headerBytes int64) (*ArchiveInfo, error) {
	limits := defaultArchiveLimits
	limits.headerBytes = headerBytes
	return walkArchive(r, limits, nil)
}

// IsWindowsDeviceName exposes the Windows device-name check for a path
// segment.
var IsWindowsDeviceName = isWindowsDeviceName

// SetBuildOutputHook installs a function Build calls with the tarball it has
// just written, before validating it, and returns a function removing it.
func SetBuildOutputHook(hook func(path string)) (restore func()) {
	buildOutputHook = hook
	return func() { buildOutputHook = nil }
}

// SetChecksumsHook installs a function Build calls after it has computed the
// source files' checksums and before it writes them into the tarball.
func SetChecksumsHook(hook func()) (restore func()) {
	checksumsHook = hook
	return func() { checksumsHook = nil }
}

// SetOpenSourceHook installs a function Build calls with each source file's
// bundled name just before it opens the file to stage it, and returns a
// function removing it.
func SetOpenSourceHook(hook func(name string)) (restore func()) {
	openSourceHook = hook
	return func() { openSourceHook = nil }
}

// SetOpenedSourceHook installs a function Build calls with each source
// file's bundled name once it has opened the file, before it checks the
// file is still the one it resolved, and returns a function removing it.
func SetOpenedSourceHook(hook func(name string)) (restore func()) {
	openedSourceHook = hook
	return func() { openedSourceHook = nil }
}

// SetStagedHook installs a function Build calls once its staged copies of
// the source files are checked and loaded, and returns a function removing
// it.
func SetStagedHook(hook func()) (restore func()) {
	stagedHook = hook
	return func() { stagedHook = nil }
}

// SetLayoutHook installs a function a Layout store calls at named points
// (see layoutHook) and returns a function removing it.
func SetLayoutHook(hook func(point, path string)) (restore func()) {
	layoutHook = hook
	return func() { layoutHook = nil }
}

// StubLayoutRename replaces the rename that moves a staged tarball into a
// layout and returns a function restoring it.
func StubLayoutRename(rename func(oldpath, newpath string) error) (restore func()) {
	layoutRename = rename
	return func() { layoutRename = os.Rename }
}

// PackLockName is the name of the lock file in a pack directory.
const PackLockName = packLockName

// SetSnapshotHook installs a function called with the cached tarball's path
// just before a frozen install extracts its private copy from it, and
// returns a function removing it.
func SetSnapshotHook(hook func(tarballPath string)) (restore func()) {
	snapshotHook = hook
	return func() { snapshotHook = nil }
}

// StubSnapshotLockRemoval makes deleting a snapshot lock file fail, as it
// does on Windows, while this process still has that file open (holds its
// lock), and returns a function restoring the real removal.
func StubSnapshotLockRemoval() (restore func()) {
	removeLockFile = func(path string) error {
		key := filepath.Clean(path)
		if abs, err := filepath.Abs(path); err == nil {
			key = abs
		}
		if _, open := heldLocks.Load(key); open {
			return &os.PathError{Op: "remove", Path: path, Err: errors.New("the process cannot access the file because it is being used by another process")}
		}
		return os.Remove(path)
	}
	return func() { removeLockFile = os.Remove }
}

// PackLockPath is the lock file serialising the stores of one digest.
var PackLockPath = packLockPath

// StoreCachedWith stores a pack whose tarball obtain writes to the path it
// is given, returning the digest it claims to have written.
func StoreCachedWith(integrity string, obtain func(dst string) (sha256hex string, err error)) (*CachedPack, error) {
	return storeCached(context.Background(), integrity, obtain, nil)
}

// GuardedDownload wraps a response body the way the client does — subject to
// its idle timeout and minimum rate, cancelling through cancel — reading the
// time from now, so a test can play out minutes of a transfer in no time.
// The returned stop must be called when the transfer is over.
func GuardedDownload(c *Client, cancel context.CancelCauseFunc, body io.Reader, now func() time.Time) (guarded io.Reader, stop func()) {
	g := c.newTransferGuard(cancel)
	if now != nil {
		g.now = now
	}
	return g.download(body), g.stop
}

// ParseIndexForTest is parseIndex: an index.json as a client reads it.
func ParseIndexForTest(data []byte) (*Index, error) { return parseIndex(data) }
