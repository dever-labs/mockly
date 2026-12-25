package pack

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"strings"
)

// Hard limits applied when reading an untrusted pack.tar.gz, whether a client
// downloaded it or a registry is ingesting a publish. Packs are mock YAML plus
// small fixtures, so these are generous while still bounding a decompression
// bomb or an entry-count flood.
const (
	MaxTarballBytes   = 64 << 20  // compressed size
	maxUnpackedBytes  = 256 << 20 // sum of all entry sizes
	maxArchiveEntries = 10000

	// maxChecksumsBytes caps the bundled CHECKSUMS.sha256, which is held in
	// memory like manifest.json and info.json (maxManifestBytes,
	// maxInfoBytes). It fits maxArchiveEntries lines of the longest allowed
	// path with room to spare.
	maxChecksumsBytes = 4 << 20

	// Allowance for tar framing on top of the entry bytes when capping the
	// decompressed stream: per entry a header block, padding and a PAX
	// extended header, plus the end-of-archive trailer.
	tarEntryOverhead = 4 << 10
	tarStreamSlack   = 1 << 20
)

// archiveLimits are the bounds the archive walker enforces. They are a
// parameter only so tests can exercise them without building a 256 MiB
// archive; production code always uses defaultArchiveLimits.
type archiveLimits struct {
	tarballBytes  int64 // compressed size
	unpackedBytes int64 // sum of all entry sizes
	entries       int
}

var defaultArchiveLimits = archiveLimits{tarballBytes: MaxTarballBytes, unpackedBytes: maxUnpackedBytes, entries: maxArchiveEntries}

// streamBytes caps the whole decompressed tar stream, independent of what any
// entry header claims.
func (l archiveLimits) streamBytes() int64 {
	return l.unpackedBytes + int64(l.entries)*tarEntryOverhead + tarStreamSlack
}

// errStreamTooLarge is returned by cappedReader once its budget is spent.
var errStreamTooLarge = errors.New("decompressed stream exceeds the size limit")

// cappedReader reads at most n bytes from r and then fails, rather than
// reporting EOF like io.LimitedReader, so an oversized stream is an explicit
// error and never mistaken for a truncated archive.
type cappedReader struct {
	r io.Reader
	n int64
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if c.n <= 0 {
		return 0, errStreamTooLarge
	}
	if int64(len(p)) > c.n {
		p = p[:c.n]
	}
	n, err := c.r.Read(p)
	c.n -= int64(n)
	return n, err
}

// errTarballTooLarge is returned by tarballReader once more than its limit
// has been read.
var errTarballTooLarge = errors.New("tarball exceeds the size limit")

// tarballReader is the compressed side of the walker: it hashes and counts
// every byte of the tarball as it is read and fails once the tarball proves
// larger than limit.
type tarballReader struct {
	r     io.Reader
	h     hash.Hash
	n     int64
	limit int64
}

func (t *tarballReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if rest := t.limit - t.n; rest <= 0 {
		// At the limit: one more byte tells "exactly the limit" (EOF) from
		// "over it".
		var one [1]byte
		n, err := t.r.Read(one[:])
		if n > 0 {
			return 0, errTarballTooLarge
		}
		return 0, err
	} else if int64(len(p)) > rest {
		p = p[:rest]
	}
	n, err := t.r.Read(p)
	t.h.Write(p[:n]) //nolint:errcheck // a hash never fails
	t.n += int64(n)
	return n, err
}

// ArchiveFile is one bundled source file of a pack, as found in its tarball.
type ArchiveFile struct {
	Name   string // slash-separated, relative, validated (see checkPackPath)
	Size   int64
	SHA256 string // hex
}

// ArchiveInfo is everything validating a pack.tar.gz establishes about it,
// without holding any of its files: only the three small metadata documents
// are kept, and one name/size/digest record per source file.
type ArchiveInfo struct {
	// Manifest and Info are the copies bundled at the archive root. The
	// bundled manifest's Tarball field is always nil (a tarball can't
	// contain its own digest); the registry fills it in for the served
	// manifest.json.
	Manifest *Manifest
	Info     *Info
	// ManifestRaw, InfoRaw and Checksums are the bundled manifest.json,
	// info.json and CHECKSUMS.sha256, byte for byte.
	ManifestRaw, InfoRaw, Checksums []byte
	// Files lists the bundled source files in archive order, each already
	// verified against CHECKSUMS.sha256. It excludes the metadata files.
	Files []ArchiveFile
	// UnpackedBytes is the total size of all entries, metadata included.
	UnpackedBytes int64
	// Tarball is the sha256 and size of the compressed stream that was read
	// — computed during the same pass, so a caller holding a path never has
	// to read the file a second time to know what it validated.
	Tarball TarballInfo
}

// Integrity is the tarball's digest in mockly.lock form ("sha256-<hex>").
func (a *ArchiveInfo) Integrity() string { return FormatIntegrity(a.Tarball.SHA256) }

// InspectArchive validates the pack.tar.gz read from r as a stream. Peak
// memory is a small constant (I/O buffers plus the metadata documents and
// per-file records), whatever the size of the pack — no entry's content is
// ever held in memory. It enforces:
//
//   - size limits: the compressed tarball (MaxTarballBytes), the sum of all
//     entry sizes, the entry count, the whole decompressed stream (so tar
//     metadata can't be used as a bomb), and each metadata document; an
//     entry whose declared size breaks a limit is refused before any of its
//     body is read;
//   - only regular files — no links, devices, directories or sparse entries
//     (old GNU or PAX "GNU.sparse.*"), which expand without consuming input;
//   - entry names that are safe and portable (see checkPackPath), with no
//     duplicates, no two names differing only in letter case, and no name
//     that is both a file and a directory;
//   - manifest.json, info.json and CHECKSUMS.sha256 present, and every source
//     file listed in CHECKSUMS.sha256 with a matching sha256 (and nothing
//     unlisted). Entries may come in any order: each file is hashed as it
//     streams past and the digests are compared once the whole archive has
//     been read;
//   - the manifest's entrypoint is one of the bundled files;
//   - a clean end: nothing but zero padding after the tar end-of-archive
//     marker, a valid gzip trailer (CRC and length), a single gzip member,
//     and no bytes after it.
//
// It does not compare the tarball's digest with anything: the digest of the
// bytes read is returned in ArchiveInfo.Tarball for the caller to check.
func InspectArchive(r io.Reader) (*ArchiveInfo, error) {
	return walkArchive(r, defaultArchiveLimits, nil)
}

// InspectArchiveFile is InspectArchive for a tarball on disk.
func InspectArchiveFile(path string) (*ArchiveInfo, error) {
	return inspectArchiveFile(path, defaultArchiveLimits, nil)
}

func inspectArchiveFile(path string, limits archiveLimits, sink entrySink) (*ArchiveInfo, error) {
	f, err := os.Open(path) //nolint:gosec // the caller's tarball
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only
	return walkArchive(f, limits, sink)
}

// entrySink receives every entry of an archive being walked — the metadata
// files included — as it streams past: its validated name, its declared size
// and its content. It must not retain body. Returning an error aborts the
// walk.
//
// Entries arrive before the archive as a whole is known to be valid (the
// checksums can only be compared at the end), so a sink that writes anything
// must write it somewhere that is discarded if the walk fails.
type entrySink func(name string, size int64, body io.Reader) error

// readRecorder remembers the first error its reader returned, which is how
// the walker tells a failing archive from a failing sink.
type readRecorder struct {
	r   io.Reader
	err error
}

func (rr *readRecorder) Read(p []byte) (int, error) {
	n, err := rr.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && rr.err == nil {
		rr.err = err
	}
	return n, err
}

// metadataLimit returns the size cap of a bundled metadata document, or
// false if name is not one.
func metadataLimit(name string) (int64, bool) {
	switch name {
	case manifestFileName:
		return maxManifestBytes, true
	case infoFileName:
		return maxInfoBytes, true
	case checksumsFileName:
		return maxChecksumsBytes, true
	}
	return 0, false
}

func walkArchive(r io.Reader, limits archiveLimits, sink entrySink) (*ArchiveInfo, error) {
	tooLarge := fmt.Errorf("pack: tarball unpacks to more than %d bytes", limits.unpackedBytes)
	// readErr words a failure to read the stream: which limit was hit, or
	// what is wrong with the bytes.
	readErr := func(doing string, err error) error {
		switch {
		case errors.Is(err, errStreamTooLarge):
			return tooLarge
		case errors.Is(err, errTarballTooLarge):
			return fmt.Errorf("pack: tarball is over the %d-byte limit", limits.tarballBytes)
		case errors.Is(err, gzip.ErrChecksum):
			return fmt.Errorf("pack: %s: tarball is corrupt (gzip checksum mismatch)", doing)
		case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
			return fmt.Errorf("pack: %s: tarball is truncated", doing)
		}
		return fmt.Errorf("pack: %s: %w", doing, err)
	}

	in := &tarballReader{r: r, h: sha256.New(), limit: limits.tarballBytes}
	// gzip must not read past the end of its member, or the bytes after it
	// could not be told from read-ahead; it only stops exactly there for an
	// io.ByteReader.
	br := bufio.NewReaderSize(in, 64<<10)
	gz, err := gzip.NewReader(br)
	if err != nil {
		if errors.Is(err, errTarballTooLarge) {
			return nil, readErr("reading tarball", err)
		}
		return nil, fmt.Errorf("pack: tarball is not gzip: %w", err)
	}
	defer gz.Close() //nolint:errcheck // read-only
	gz.Multistream(false)

	// The stream cap is what actually bounds decompression: the per-entry
	// checks below trust header sizes, and tar metadata (e.g. a run of PAX
	// extended headers) is consumed without ever becoming an entry.
	stream := &cappedReader{r: gz, n: limits.streamBytes()}
	tr := tar.NewReader(stream)

	info := &ArchiveInfo{}
	names := newNameSet(limits.entries)
	digests := map[string]string{}  // source file -> sha256 hex
	metadata := map[string][]byte{} // the three metadata documents
	copyBuf := make([]byte, 64<<10)
	entries := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, readErr("reading tarball", err)
		}
		// Sparse entries expand to their logical size without consuming
		// input, so no cap on the stream bounds them. archive/tar expands
		// the PAX flavour transparently (the entry looks like a regular
		// file), hence the look at the raw records.
		for key := range hdr.PAXRecords {
			if strings.HasPrefix(key, "GNU.sparse.") {
				return nil, fmt.Errorf("pack: tarball entry %q is a sparse file, which is not allowed in a pack", hdr.Name)
			}
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("pack: tarball entry %q is not a regular file (it is %s)", hdr.Name, tarTypeName(hdr.Typeflag))
		}
		name, err := cleanEntryName(hdr.Name)
		if err != nil {
			return nil, err
		}
		if err := names.add(name); err != nil {
			return nil, fmt.Errorf("pack: tarball has %w", err)
		}
		if entries >= limits.entries {
			return nil, fmt.Errorf("pack: tarball has more than %d entries", limits.entries)
		}
		entries++
		// Compared against the remaining budget, not as total+hdr.Size, which
		// a huge declared size would overflow past the limit.
		if hdr.Size < 0 || hdr.Size > limits.unpackedBytes-info.UnpackedBytes {
			return nil, tooLarge
		}
		limit, isMetadata := metadataLimit(name)
		if isMetadata && hdr.Size > limit {
			return nil, fmt.Errorf("pack: the tarball's %s is %d bytes, over the %d-byte limit", name, hdr.Size, limit)
		}

		// One pass over the body: hash it, keep it if it is metadata, and
		// hand it to the sink.
		h := sha256.New()
		src := &readRecorder{r: tr}
		var body io.Reader = io.TeeReader(src, h)
		var kept *bytes.Buffer
		if isMetadata {
			kept = bytes.NewBuffer(make([]byte, 0, hdr.Size))
			body = io.TeeReader(body, kept)
		}
		var sinkErr error
		if sink != nil {
			sinkErr = sink(name, hdr.Size, body)
		}
		if sinkErr == nil {
			// Whatever the sink left unread still has to be hashed.
			_, sinkErr = io.CopyBuffer(io.Discard, body, copyBuf)
		}
		if src.err != nil {
			return nil, readErr(fmt.Sprintf("reading %q", name), src.err)
		}
		if sinkErr != nil {
			return nil, sinkErr
		}
		info.UnpackedBytes += hdr.Size
		if isMetadata {
			metadata[name] = kept.Bytes()
		} else {
			sum := hex.EncodeToString(h.Sum(nil))
			digests[name] = sum
			info.Files = append(info.Files, ArchiveFile{Name: name, Size: hdr.Size, SHA256: sum})
		}
	}

	// The tar reader stops at the end-of-archive marker. Read on to the end
	// of the gzip stream: that is what verifies its CRC, and anything but
	// zero padding there is data the reader never looked at.
	for {
		n, err := stream.Read(copyBuf)
		for _, b := range copyBuf[:n] {
			if b != 0 {
				return nil, errors.New("pack: tarball has data after the end-of-archive marker")
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, readErr("reading tarball", err)
		}
	}
	// One gzip member, and nothing after it.
	if _, err := br.Peek(1); err == nil {
		return nil, errors.New("pack: tarball has data after the end of the gzip stream")
	} else if !errors.Is(err, io.EOF) {
		return nil, readErr("reading tarball", err)
	}
	info.Tarball = TarballInfo{SHA256: hex.EncodeToString(in.h.Sum(nil)), SizeBytes: in.n}

	for _, name := range []string{manifestFileName, infoFileName, checksumsFileName} {
		if _, ok := metadata[name]; !ok {
			return nil, fmt.Errorf("pack: tarball is missing %s", name)
		}
	}
	info.ManifestRaw, info.InfoRaw, info.Checksums = metadata[manifestFileName], metadata[infoFileName], metadata[checksumsFileName]
	if info.Manifest, err = parseManifest(info.ManifestRaw); err != nil {
		return nil, err
	}
	if info.Info, err = parseInfo(info.InfoRaw); err != nil {
		return nil, err
	}
	if err := verifyChecksums(info.Checksums, digests); err != nil {
		return nil, err
	}
	if _, ok := digests[info.Manifest.Entrypoint]; !ok {
		return nil, fmt.Errorf("pack: entrypoint %q is not in the tarball", info.Manifest.Entrypoint)
	}
	return info, nil
}

// tarTypeName describes a tar entry type for an error message.
func tarTypeName(flag byte) string {
	switch flag {
	case tar.TypeLink:
		return "a hard link"
	case tar.TypeSymlink:
		return "a symbolic link"
	case tar.TypeChar:
		return "a character device"
	case tar.TypeBlock:
		return "a block device"
	case tar.TypeDir:
		return "a directory"
	case tar.TypeFifo:
		return "a fifo"
	case tar.TypeGNUSparse:
		return "a sparse file"
	}
	return fmt.Sprintf("of tar type %q", flag)
}

// cleanEntryName normalizes a tar entry name and rejects anything that could
// escape the extraction directory or that can't be extracted the same way on
// every platform (see checkPackPath).
func cleanEntryName(name string) (string, error) {
	if !validPackPath(name) {
		return "", fmt.Errorf("pack: unsafe tarball entry %q", name)
	}
	name = path.Clean(name)
	if err := checkPackPath(name); err != nil {
		return "", fmt.Errorf("pack: unsafe tarball entry %q: %w", name, err)
	}
	return name, nil
}

// validPackPath reports whether a slash-separated pack file path is safe to
// bundle and extract: relative, non-empty, no backslashes, no "..". Any ".."
// in a name is refused outright — not only ".." path segments — which keeps
// the rule trivially auditable.
func validPackPath(name string) bool {
	return name != "" && !path.IsAbs(name) && !strings.Contains(name, `\`) &&
		!strings.Contains(name, "..") && path.Clean(name) != "."
}

// verifyChecksums checks CHECKSUMS.sha256 ("<hex>  <path>" lines) against the
// sha256 of each source file: every file listed, every listed file present
// and matching.
func verifyChecksums(checksums []byte, digests map[string]string) error {
	listed := make(map[string]bool, len(digests))
	for _, line := range strings.Split(strings.TrimRight(string(checksums), "\n"), "\n") {
		if line == "" {
			continue
		}
		want, name, ok := strings.Cut(line, "  ")
		if !ok {
			return fmt.Errorf("pack: malformed %s line %q", checksumsFileName, line)
		}
		got, present := digests[name]
		if !present {
			return fmt.Errorf("pack: %s lists %q, which is not in the pack", checksumsFileName, name)
		}
		if listed[name] {
			return fmt.Errorf("pack: %s lists %q more than once", checksumsFileName, name)
		}
		if got != want {
			return fmt.Errorf("pack: checksum mismatch for %q", name)
		}
		listed[name] = true
	}
	for name := range digests {
		if !listed[name] {
			return fmt.Errorf("pack: file %q is not listed in %s", name, checksumsFileName)
		}
	}
	return nil
}
