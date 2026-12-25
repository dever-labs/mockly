package pack

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/dever-labs/mockly/internal/config"
)

// Bundled metadata filenames placed at the tarball root.
const (
	manifestFileName  = "manifest.json"
	infoFileName      = "info.json"
	checksumsFileName = "CHECKSUMS.sha256"
)

// BuildOptions tunes a Build call.
type BuildOptions struct {
	// OutputPath, if set, writes the tarball there instead of the ref-keyed
	// build store (mirrors `docker build -o`). Ignored when DryRun is set.
	OutputPath string
	// DryRun resolves and reports the file list without writing a tarball.
	DryRun bool
}

// BuildResult describes a completed (or dry-run) build.
type BuildResult struct {
	Ref         Reference
	Files       []string // source-relative paths bundled, sorted
	TotalBytes  int64    // uncompressed total of bundled source files
	TarballPath string   // where the tarball was written ("" on dry-run)
	Manifest    *Manifest
	Info        *Info
	Tarball     *TarballInfo // digest/size of the written tarball (nil on dry-run)
}

// fixedModTime pins tar entry mod times to the Unix epoch so repeated builds
// of identical content produce byte-identical tarballs (stable content
// digests).
var fixedModTime = time.Unix(0, 0).UTC()

// Build bundles a pack source directory into a pack.tar.gz tagged with ref. It
// validates pack.yaml, parses the entrypoint as a valid Mockly config, resolves
// the include allow-list (every glob must match at least one file), and writes
// the tarball containing manifest.json + info.json + the entrypoint + included
// files (at their original relative paths) + CHECKSUMS.sha256. No network I/O.
//
// Nothing outside the source directory is ever bundled. Symbolic links are
// not followed blindly:
//
//   - a link (to a file or a directory, at any level of a bundled path)
//     whose target is outside the source directory fails the build, naming
//     the link — a pack is built from its directory and from nothing else,
//     whoever wrote the directory;
//   - a link to a file inside the source directory is bundled as a regular
//     file with the target's content, under the link's own path (a pack
//     holds no links);
//   - "*" and "**" do not descend into a linked directory. Files under one
//     are bundled only when an include pattern names the link itself
//     ("fixtures/shared/*.json" where "shared" is a link), and then only if
//     it stays inside the source directory.
func Build(sourceDir string, ref Reference, opts BuildOptions) (*BuildResult, error) {
	// ref may have been built by hand rather than parsed.
	if err := validateTag(ref.Tag, ref.String()); err != nil {
		return nil, err
	}
	pf, err := LoadPackFile(sourceDir)
	if err != nil {
		return nil, err
	}

	// Cleaned, so "./mockly.yaml" names the same tarball entry the manifest does.
	entrypoint := filepath.Clean(pf.EntrypointOrDefault())
	src, err := newSourceTree(sourceDir)
	if err != nil {
		return nil, err
	}
	// (pack.yaml validation has established that entrypoint is relative and
	// does not climb out of the directory with "..".)
	entrypointPath, isDir, err := src.resolve(filepath.ToSlash(entrypoint))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("pack: entrypoint %q not found in %q", entrypoint, sourceDir)
	case err != nil:
		return nil, fmt.Errorf("pack: entrypoint %q: %w", entrypoint, err)
	case isDir:
		return nil, fmt.Errorf("pack: entrypoint %q is a directory", entrypoint)
	}
	cfg, err := config.Load(entrypointPath)
	if err != nil {
		return nil, fmt.Errorf("pack: entrypoint %q is not a valid mockly config: %w", entrypoint, err)
	}

	included, err := resolveIncludes(src, pf.Include, entrypoint)
	if err != nil {
		return nil, err
	}

	// Source files bundled at their original relative paths: entrypoint first,
	// then the included allow-list, sorted and de-duplicated.
	sourceFiles := dedupeSorted(append([]string{filepath.ToSlash(entrypoint)}, included...))

	// The same name rules the reader applies, so a pack that can't be
	// published or installed everywhere is refused here, by name.
	names := newNameSet(maxArchiveEntries)
	for _, rel := range sourceFiles {
		for _, meta := range metadataNames {
			if rel == meta {
				return nil, fmt.Errorf("pack: cannot bundle %q: that name is reserved for the pack's own metadata", rel)
			}
		}
		if err := checkPackPath(rel); err != nil {
			return nil, fmt.Errorf("pack: cannot bundle %q: %w", rel, err)
		}
		if err := names.add(rel); err != nil {
			return nil, fmt.Errorf("pack: cannot bundle %q: the pack would have %w", rel, err)
		}
	}
	// A path too long for a plain tar header costs an extended header, and
	// a pack's allowance for those is bounded (see maxTarHeaderBytes).
	longNames := 0
	for _, rel := range sourceFiles {
		if needsExtendedHeader(rel) {
			longNames++
		}
	}
	if most := maxTarHeaderBytes / tarPAXHeaderBytes; longNames > most {
		return nil, fmt.Errorf("pack: %d files have a path too long for a plain tar header (over 100 bytes, with no \"/\" splitting it into at most 155 + 100 bytes); a pack can hold at most %d such files — shorten their names", longNames, most)
	}
	if len(sourceFiles)+len(metadataNames) > maxArchiveEntries {
		return nil, fmt.Errorf("pack: %d files is over the limit of %d per pack", len(sourceFiles), maxArchiveEntries-len(metadataNames))
	}

	// Where each bundled path's content really is (see sourceTree), and how
	// much there is of it.
	var totalBytes int64
	files := make([]sourceFile, 0, len(sourceFiles))
	for _, rel := range sourceFiles {
		real, _, err := src.resolve(rel)
		if err != nil {
			return nil, fmt.Errorf("pack: cannot bundle %q: %w", rel, err)
		}
		fi, err := os.Lstat(real)
		if err != nil {
			return nil, fmt.Errorf("pack: stat %q: %w", rel, err)
		}
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("pack: cannot bundle %q: not a regular file", rel)
		}
		totalBytes += fi.Size()
		files = append(files, sourceFile{name: rel, path: real})
	}
	if totalBytes > maxUnpackedBytes {
		return nil, fmt.Errorf("pack: the bundled files total %d bytes, over the %d-byte limit per pack", totalBytes, maxUnpackedBytes)
	}

	manifest := &Manifest{
		SchemaVersion:    SchemaVersion,
		Name:             ref.Repository(),
		Tag:              ref.tagOrLatest(),
		Entrypoint:       filepath.ToSlash(entrypoint),
		MocklyMinVersion: pf.MocklyMinVersion,
		Footprint:        ComputeFootprint(cfg),
	}
	info := &Info{
		SchemaVersion: SchemaVersion,
		Name:          ref.Repository(),
		Tag:           ref.tagOrLatest(),
		Description:   pf.Description,
		License:       pf.License,
		Owner:         pf.Owner,
		Tags:          pf.Tags,
		Mocks:         summarizeMocks(cfg),
	}

	// Fail now, not at publish time (or worse, after a registry accepted a
	// version no client can read): the served manifest also carries the
	// tarball digest, so size it with one filled in.
	served := *manifest
	served.Tarball = &TarballInfo{SHA256: strings.Repeat("0", sha256.Size*2), SizeBytes: MaxTarballBytes}
	if _, _, err := marshalMetadata(&served, info); err != nil {
		return nil, err
	}

	result := &BuildResult{
		Ref:        ref,
		Files:      sourceFiles,
		TotalBytes: totalBytes,
		Manifest:   manifest,
		Info:       info,
	}
	if opts.DryRun {
		return result, nil
	}

	outPath := opts.OutputPath
	if outPath == "" {
		if outPath, err = BuildStorePath(ref); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return nil, fmt.Errorf("pack: creating output dir: %w", err)
	}

	tb, unpacked, err := writeTarball(outPath, files, manifest, info)
	if err == nil && buildOutputHook != nil {
		buildOutputHook(outPath)
	}
	if err == nil {
		// The size of what was actually read, which is what was packed.
		result.TotalBytes = unpacked
		// Whatever was just written must be something a registry and a
		// client will accept: read it back through the same validation.
		var built *ArchiveInfo
		if built, err = InspectArchiveFile(outPath); err == nil && built.Tarball.SHA256 != tb.SHA256 {
			err = fmt.Errorf("pack: %s changed while it was being checked", outPath)
		}
		if err != nil {
			err = fmt.Errorf("pack: the built tarball is not a valid pack: %w", err)
		}
	}
	if err != nil {
		os.Remove(outPath) //nolint:errcheck,gosec // don't leave an unusable tarball behind
		return nil, err
	}
	result.TarballPath = outPath
	result.Tarball = tb
	return result, nil
}

// buildOutputHook, if set, is called with the path of the tarball Build has
// just written, before Build validates it. Tests use it to stand in for the
// disk corrupting the file.
var buildOutputHook func(path string)

// checksumsHook, if set, is called between the two reads Build makes of the
// source files. Tests use it to change a file in that window.
var checksumsHook func()

// sourceFile is one file to bundle: its path in the pack and where its
// content is read from.
type sourceFile struct {
	name string // slash-separated, relative to the pack root
	path string // the real file (all symlinks resolved)
}

// sourceTree is a pack source directory, for resolving the files to bundle
// without ever leaving it (see Build for the symlink rules).
type sourceTree struct {
	dir  string // as given
	real string // with all symlinks resolved
}

func newSourceTree(dir string) (*sourceTree, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("pack: source directory %q: %w", dir, err)
	}
	if real, err = filepath.Abs(real); err != nil {
		return nil, fmt.Errorf("pack: source directory %q: %w", dir, err)
	}
	return &sourceTree{dir: dir, real: real}, nil
}

// contains reports whether the (real, absolute) path is the tree's root or
// something under it.
func (t *sourceTree) contains(path string) bool {
	return path == t.real || strings.HasPrefix(path, strings.TrimSuffix(t.real, string(filepath.Separator))+string(filepath.Separator))
}

// resolve returns the real location of the slash-separated relative path
// rel, following symbolic links only as long as they stay inside the tree,
// and whether it is a directory. Each component is examined with Lstat, so
// the error for a link that leaves the tree names that link.
func (t *sourceTree) resolve(rel string) (real string, isDir bool, err error) {
	cur := t.real
	walked := ""
	for rest, more := rel, true; more; {
		var seg string
		seg, rest, more = strings.Cut(rest, "/")
		walked = path.Join(walked, seg)
		next := filepath.Join(cur, seg)
		fi, err := os.Lstat(next)
		if err != nil {
			return "", false, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(next)
			if err != nil {
				return "", false, fmt.Errorf("%q is a symbolic link that can't be resolved: %w", walked, err)
			}
			if target, err = filepath.Abs(target); err != nil {
				return "", false, err
			}
			if !t.contains(target) {
				return "", false, fmt.Errorf("%q is a symbolic link to %q, which is outside the pack directory %q; a pack only bundles files from its own directory", walked, target, t.dir)
			}
			next = target
		}
		cur = next
	}
	fi, err := os.Lstat(cur)
	if err != nil {
		return "", false, err
	}
	return cur, fi.IsDir(), nil
}

// resolveIncludes expands the pack.yaml include allow-list against the source
// directory. Each glob must match at least one file (dead-glob/typo
// protection). Returns source-relative slash paths, directories dropped.
func resolveIncludes(src *sourceTree, patterns []string, entrypoint string) ([]string, error) {
	fsys := os.DirFS(src.dir)
	var out []string
	for _, pat := range patterns {
		pat = filepath.ToSlash(pat)
		// WithNoFollow: wildcards don't walk through linked directories (a
		// link to "/" or to a parent would otherwise be walked in full, or
		// for ever). A link that matches is returned as it is, whatever it
		// points at, and vetted below.
		matches, err := doublestar.Glob(fsys, pat, doublestar.WithFilesOnly(), doublestar.WithNoFollow())
		if err != nil {
			return nil, fmt.Errorf("pack: invalid include glob %q: %w", pat, err)
		}
		files := 0
		for _, m := range matches {
			if !validPackPath(m) {
				return nil, fmt.Errorf("pack: cannot bundle %q: file names containing \"..\" are not allowed in packs", m)
			}
			_, isDir, err := src.resolve(m)
			if err != nil {
				return nil, fmt.Errorf("pack: cannot bundle %q (matched by the include glob %q): %w", m, pat, err)
			}
			if isDir {
				continue // a link to a directory inside the pack: not a file
			}
			files++
			out = append(out, m)
		}
		if files == 0 {
			return nil, fmt.Errorf("pack: include glob %q matched no files", pat)
		}
	}
	// The entrypoint is always bundled separately; don't double-count it if an
	// include glob also happens to match it.
	ep := filepath.ToSlash(entrypoint)
	filtered := out[:0]
	for _, m := range out {
		if m != ep {
			filtered = append(filtered, m)
		}
	}
	return filtered, nil
}

// writeTarball streams a reproducible gzip-compressed tar to outPath while
// hashing the exact bytes written, returning the tarball's sha256 and size
// and the total size of the source files as they were read.
func writeTarball(outPath string, files []sourceFile, manifest *Manifest, info *Info) (*TarballInfo, int64, error) {
	f, err := os.Create(outPath)
	if err != nil {
		return nil, 0, fmt.Errorf("pack: creating tarball: %w", err)
	}
	// Only reached on error paths; the success path closes and checks below.
	defer f.Close() //nolint:errcheck

	hasher := sha256.New()
	counter := &countingWriter{}
	gz := gzip.NewWriter(io.MultiWriter(f, hasher, counter))
	tw := tar.NewWriter(gz)

	manifestJSON, err := marshalJSON(manifest)
	if err != nil {
		return nil, 0, err
	}
	infoJSON, err := marshalJSON(info)
	if err != nil {
		return nil, 0, err
	}

	// Per-file checksums over the bundled source files (sha256sum format).
	// Each file is read once here — its digest and its size come from that
	// one read — and once more into the tarball, where the second read must
	// reproduce both.
	checksums, sums, err := buildChecksums(files)
	if err != nil {
		return nil, 0, err
	}
	if checksumsHook != nil {
		checksumsHook()
	}

	// Metadata first, then source files in sorted order — fully deterministic.
	if err := writeTarBytes(tw, manifestFileName, manifestJSON); err != nil {
		return nil, 0, err
	}
	if err := writeTarBytes(tw, infoFileName, infoJSON); err != nil {
		return nil, 0, err
	}
	var unpacked int64
	for _, file := range files {
		if err := writeTarFile(tw, file, sums[file.name]); err != nil {
			return nil, 0, err
		}
		unpacked += sums[file.name].size
	}
	if err := writeTarBytes(tw, checksumsFileName, checksums); err != nil {
		return nil, 0, err
	}

	if err := tw.Close(); err != nil {
		return nil, 0, fmt.Errorf("pack: finalizing tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, 0, fmt.Errorf("pack: finalizing gzip: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, 0, fmt.Errorf("pack: closing tarball: %w", err)
	}
	return &TarballInfo{SHA256: hex.EncodeToString(hasher.Sum(nil)), SizeBytes: counter.n}, unpacked, nil
}

// writeTarBytes writes one regular-file entry with deterministic metadata.
func writeTarBytes(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{
		Name:    path.Clean(name),
		Mode:    0o644,
		Size:    int64(len(data)),
		ModTime: fixedModTime,
		Format:  tar.FormatPAX,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("pack: writing tar header for %q: %w", name, err)
	}
	if _, err := tw.Write(data); err != nil {
		return fmt.Errorf("pack: writing tar body for %q: %w", name, err)
	}
	return nil
}

// fileSum is the sha256 (hex) and size of a source file, from one read of it.
type fileSum struct {
	sha256 string
	size   int64
}

// writeTarFile streams one source file into the tarball as a regular-file
// entry with deterministic metadata. want is what its checksum line was
// computed from: a file that reads differently now — another size, or other
// bytes of the same size — fails the build rather than producing a tarball
// whose CHECKSUMS.sha256 does not describe it.
func writeTarFile(tw *tar.Writer, file sourceFile, want fileSum) error {
	f, err := os.Open(file.path) //nolint:gosec // a file of the pack being built
	if err != nil {
		return fmt.Errorf("pack: reading %q: %w", file.name, err)
	}
	defer f.Close() //nolint:errcheck // read-only
	hdr := &tar.Header{
		Name:    path.Clean(file.name),
		Mode:    0o644,
		Size:    want.size,
		ModTime: fixedModTime,
		Format:  tar.FormatPAX,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("pack: writing tar header for %q: %w", file.name, err)
	}
	h := sha256.New()
	// One byte more than expected is enough to know the file grew.
	n, err := copyStream(io.MultiWriter(tw, h), io.LimitReader(f, want.size+1))
	switch {
	case err != nil && !errors.Is(err, tar.ErrWriteTooLong):
		return fmt.Errorf("pack: writing tar body for %q: %w", file.name, err)
	case n != want.size || err != nil:
		return fmt.Errorf("pack: %q changed while it was being packed (its size is no longer %d bytes)", file.name, want.size)
	case hex.EncodeToString(h.Sum(nil)) != want.sha256:
		return fmt.Errorf("pack: %q changed while it was being packed (same size, other content)", file.name)
	}
	return nil
}

// buildChecksums produces sha256sum-style "<hex>  <relpath>\n" lines for the
// bundled source files, sorted by path, and the digest and size of each file
// as read.
func buildChecksums(files []sourceFile) ([]byte, map[string]fileSum, error) {
	lines := make([]string, 0, len(files))
	sums := make(map[string]fileSum, len(files))
	for _, file := range files {
		sum, n, err := hashFile(file.path)
		if err != nil {
			return nil, nil, fmt.Errorf("pack: reading %q for checksum: %w", file.name, err)
		}
		sums[file.name] = fileSum{sha256: sum, size: n}
		lines = append(lines, fmt.Sprintf("%s  %s", sum, file.name))
	}
	sort.Strings(lines)
	return []byte(strings.Join(lines, "\n") + "\n"), sums, nil
}

// copyBuffers are the buffers streamed copies run through. io.Copy allocates
// a fresh 32 KiB one per call, which for a pack of 10,000 small files is
// 320 MiB of garbage per pass.
var copyBuffers = sync.Pool{New: func() any { b := make([]byte, 64<<10); return &b }}

// copyStream is io.Copy through a pooled buffer.
func copyStream(dst io.Writer, src io.Reader) (int64, error) {
	buf := copyBuffers.Get().(*[]byte)
	defer copyBuffers.Put(buf)
	// (The wrappers keep io.CopyBuffer on the buffer it was given.)
	return io.CopyBuffer(struct{ io.Writer }{dst}, struct{ io.Reader }{src}, *buf)
}

// hashFile returns the sha256 (hex) and size of the file at path, read as a
// stream.
func hashFile(path string) (sum string, size int64, err error) {
	f, err := os.Open(path) //nolint:gosec // callers pass their own files
	if err != nil {
		return "", 0, err
	}
	defer f.Close() //nolint:errcheck // read-only
	h := sha256.New()
	if size, err = copyStream(h, f); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

func marshalJSON(v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("pack: marshaling %T: %w", v, err)
	}
	return append(b, '\n'), nil
}

// countingWriter tallies bytes written (the compressed tarball size).
type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}

// summarizeMocks builds the human-facing mock list for info.json across the
// path/service-routed protocols (best-effort; other protocols omitted).
func summarizeMocks(cfg *config.Config) []MockSummary {
	if cfg == nil {
		return nil
	}
	var out []MockSummary
	p := &cfg.Protocols
	if h := p.HTTP; h != nil {
		for _, m := range h.Mocks {
			method := m.Request.Method
			if method == "" {
				method = "ANY"
			}
			out = append(out, MockSummary{ID: m.ID, Protocol: "http", Surface: method + " " + httpMockPath(m)})
		}
	}
	if g := p.GRPC; g != nil {
		for _, svc := range g.Services {
			for _, m := range svc.Mocks {
				out = append(out, MockSummary{ID: m.ID, Protocol: "grpc", Surface: m.Method})
			}
		}
	}
	if gq := p.GraphQL; gq != nil {
		for _, m := range gq.Mocks {
			surface := strings.TrimSpace(m.OperationType + " " + m.OperationName)
			out = append(out, MockSummary{ID: m.ID, Protocol: "graphql", Surface: surface})
		}
	}
	if ws := p.WebSocket; ws != nil {
		for _, m := range ws.Mocks {
			out = append(out, MockSummary{ID: m.ID, Protocol: "websocket", Surface: m.Path})
		}
	}
	return out
}
