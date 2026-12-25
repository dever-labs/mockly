package pack

// Unexported helpers the external tests exercise directly.
var (
	ProtocolShapeError = protocolShapeError
	PrefixPath         = prefixPath
	PrefixRegex        = prefixRegex
)

// ReadArchiveWithLimits is ReadArchive with test-sized limits, so the size and
// entry-count bounds can be exercised without building a 256 MiB archive.
func ReadArchiveWithLimits(tarball []byte, unpackedBytes int64, entries int) (*Archive, error) {
	return readArchive(tarball, archiveLimits{unpackedBytes: unpackedBytes, entries: entries})
}
