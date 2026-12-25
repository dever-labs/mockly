package pack

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

	// Allowance for tar framing on top of the entry bytes when capping the
	// decompressed stream: per entry a header block, padding and a PAX
	// extended header, plus the end-of-archive trailer.
	tarEntryOverhead = 4 << 10
	tarStreamSlack   = 1 << 20
)

// archiveLimits are the bounds ReadArchive enforces. They are a parameter of
// readArchive only so tests can exercise them without building a 256 MiB
// archive; production code always uses defaultArchiveLimits.
type archiveLimits struct {
	unpackedBytes int64 // sum of all entry sizes
	entries       int
}

var defaultArchiveLimits = archiveLimits{unpackedBytes: maxUnpackedBytes, entries: maxArchiveEntries}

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

// Archive is the validated content of a pack.tar.gz.
type Archive struct {
	// Manifest and Info are the copies bundled at the archive root. The bundled
	// manifest's Tarball field is always nil (a tarball can't contain its own
	// digest); the registry fills it in for the served manifest.json.
	Manifest *Manifest
	Info     *Info
	// Files maps each bundled source file (slash-separated, relative) to its
	// bytes. It excludes manifest.json, info.json and CHECKSUMS.sha256.
	Files map[string][]byte
	// Checksums is the bundled CHECKSUMS.sha256, already verified against
	// Files. The cache keeps it so cached files can be re-verified later.
	Checksums []byte
}

// ReadArchive decompresses and validates a pack.tar.gz held in memory:
//
//   - only regular files, at clean relative paths that stay inside the pack
//     (no absolute paths, "..", links, devices or duplicate entries);
//   - manifest.json, info.json and CHECKSUMS.sha256 present, and every source
//     file listed in CHECKSUMS.sha256 with a matching sha256 (and nothing
//     unlisted);
//   - the manifest's entrypoint is one of the bundled files;
//   - size and entry-count limits.
//
// It does not check the tarball's own digest; callers verify that against the
// lock / served manifest before calling ReadArchive.
func ReadArchive(tarball []byte) (*Archive, error) {
	return readArchive(tarball, defaultArchiveLimits)
}

func readArchive(tarball []byte, limits archiveLimits) (*Archive, error) {
	if len(tarball) > MaxTarballBytes {
		return nil, fmt.Errorf("pack: tarball is %d bytes, over the %d-byte limit", len(tarball), MaxTarballBytes)
	}
	gz, err := gzip.NewReader(bytes.NewReader(tarball))
	if err != nil {
		return nil, fmt.Errorf("pack: tarball is not gzip: %w", err)
	}
	defer gz.Close() //nolint:errcheck // read-only

	entries := map[string][]byte{}
	var total int64
	// The stream cap is what actually bounds decompression: the per-entry
	// checks below trust header sizes, and tar metadata (e.g. a run of PAX
	// extended headers) is consumed without ever becoming an entry.
	tr := tar.NewReader(&cappedReader{r: gz, n: limits.streamBytes()})
	tooLarge := fmt.Errorf("pack: tarball unpacks to more than %d bytes", limits.unpackedBytes)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if errors.Is(err, errStreamTooLarge) {
			return nil, tooLarge
		}
		if err != nil {
			return nil, fmt.Errorf("pack: reading tarball: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("pack: tarball entry %q is not a regular file", hdr.Name)
		}
		name, err := cleanEntryName(hdr.Name)
		if err != nil {
			return nil, err
		}
		if _, dup := entries[name]; dup {
			return nil, fmt.Errorf("pack: tarball has duplicate entry %q", name)
		}
		if len(entries) >= limits.entries {
			return nil, fmt.Errorf("pack: tarball has more than %d entries", limits.entries)
		}
		// Compared against the remaining budget, not as total+hdr.Size, which
		// a huge declared size would overflow past the limit.
		if hdr.Size < 0 || hdr.Size > limits.unpackedBytes-total {
			return nil, tooLarge
		}
		data, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
		if errors.Is(err, errStreamTooLarge) {
			return nil, tooLarge
		}
		if err != nil {
			return nil, fmt.Errorf("pack: reading %q: %w", name, err)
		}
		if int64(len(data)) != hdr.Size {
			return nil, fmt.Errorf("pack: tarball entry %q size mismatch", name)
		}
		total += hdr.Size
		entries[name] = data
	}

	manifestData, ok := entries[manifestFileName]
	if !ok {
		return nil, fmt.Errorf("pack: tarball is missing %s", manifestFileName)
	}
	manifest, err := parseManifest(manifestData)
	if err != nil {
		return nil, err
	}
	infoData, ok := entries[infoFileName]
	if !ok {
		return nil, fmt.Errorf("pack: tarball is missing %s", infoFileName)
	}
	info, err := parseInfo(infoData)
	if err != nil {
		return nil, err
	}
	checksums, ok := entries[checksumsFileName]
	if !ok {
		return nil, fmt.Errorf("pack: tarball is missing %s", checksumsFileName)
	}
	delete(entries, manifestFileName)
	delete(entries, infoFileName)
	delete(entries, checksumsFileName)

	if err := verifyChecksums(checksums, entries); err != nil {
		return nil, err
	}
	if _, ok := entries[manifest.Entrypoint]; !ok {
		return nil, fmt.Errorf("pack: entrypoint %q is not in the tarball", manifest.Entrypoint)
	}
	return &Archive{Manifest: manifest, Info: info, Files: entries, Checksums: checksums}, nil
}

// cleanEntryName normalizes a tar entry name and rejects anything that could
// escape the extraction directory. Any ".." in a name is refused outright —
// not only ".." path segments — which also keeps the rule trivially auditable;
// Build refuses to bundle such files (validPackPath), so no legitimately
// built pack is affected.
func cleanEntryName(name string) (string, error) {
	if !validPackPath(name) {
		return "", fmt.Errorf("pack: unsafe tarball entry %q", name)
	}
	return path.Clean(name), nil
}

// validPackPath reports whether a slash-separated pack file path is safe to
// bundle and extract: relative, non-empty, no backslashes, no "..".
func validPackPath(name string) bool {
	return name != "" && !path.IsAbs(name) && !strings.Contains(name, `\`) &&
		!strings.Contains(name, "..") && path.Clean(name) != "."
}

// verifyChecksums checks CHECKSUMS.sha256 ("<hex>  <path>" lines) against the
// source files (of a tarball, or of a cached pack): every file listed, every
// listed file present and matching.
func verifyChecksums(checksums []byte, files map[string][]byte) error {
	listed := map[string]bool{}
	for _, line := range strings.Split(strings.TrimRight(string(checksums), "\n"), "\n") {
		if line == "" {
			continue
		}
		want, name, ok := strings.Cut(line, "  ")
		if !ok {
			return fmt.Errorf("pack: malformed %s line %q", checksumsFileName, line)
		}
		data, present := files[name]
		if !present {
			return fmt.Errorf("pack: %s lists %q, which is not in the pack", checksumsFileName, name)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != want {
			return fmt.Errorf("pack: checksum mismatch for %q", name)
		}
		listed[name] = true
	}
	for name := range files {
		if !listed[name] {
			return fmt.Errorf("pack: file %q is not listed in %s", name, checksumsFileName)
		}
	}
	return nil
}
