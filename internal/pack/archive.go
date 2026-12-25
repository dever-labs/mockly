package pack

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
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
	// DryRun runs the whole build — every check included — and reports the
	// file list, but leaves no tarball behind.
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
	// Warnings are things a consumer's Mockly will ignore in this pack
	// (record mode, a JetStream store_dir, ...), as LoadPackConfig reports
	// them.
	Warnings []string
}

// fixedModTime pins tar entry mod times to the Unix epoch so repeated builds
// of identical content produce byte-identical tarballs (stable content
// digests).
var fixedModTime = time.Unix(0, 0).UTC()

// maxBuiltTarballBytes is MaxTarballBytes, as a variable so a test can build
// an "oversized" pack without writing 64 MiB.
var maxBuiltTarballBytes int64 = MaxTarballBytes

// Build bundles a pack source directory into a pack.tar.gz tagged with ref,
// which must carry an exact version. It validates pack.yaml, resolves the
// include allow-list (every glob must match at least one file), and writes
// the tarball containing manifest.json + info.json + the entrypoint +
// included files (at their original relative paths) + CHECKSUMS.sha256. No
// network I/O.
//
// A published version is immutable, so Build refuses to produce anything a
// consumer could not use — and judges that the way a consumer's Mockly will,
// not by how the pack looks on the author's machine:
//
//   - the files to bundle are copied into a staging directory, and the mock
//     config is loaded from there with LoadPackConfig: sandboxed (no
//     environment variables, nothing outside the bundled files) and
//     validated. The manifest's footprint and the mock summaries are
//     computed from that load;
//   - the finished tarball must be within MaxTarballBytes and is then put
//     through CheckLoadable: extracted and loaded once more, exactly as
//     `mockly start` loads a cached pack.
//
// A dry run does all of it too, into a temporary file.
func Build(sourceDir string, ref Reference, opts BuildOptions) (*BuildResult, error) {
	if !ref.IsExact() {
		return nil, fmt.Errorf("pack: a pack is built as one exact version, but %q has %s; give it a full version, e.g. %s:1.0.0",
			ref.String(), describeInexactTag(ref), ref.RepositoryRef())
	}
	pf, err := LoadPackFile(sourceDir)
	if err != nil {
		return nil, err
	}

	// Cleaned, so "./mockly.yaml" names the same tarball entry the manifest does.
	entrypoint := filepath.Clean(pf.EntrypointOrDefault())
	entrypointPath := filepath.Join(sourceDir, entrypoint)
	if _, err := os.Stat(entrypointPath); err != nil {
		return nil, fmt.Errorf("pack: entrypoint %q not found in %q", entrypoint, sourceDir)
	}

	included, err := resolveIncludes(sourceDir, pf.Include, entrypoint)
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
	if len(sourceFiles)+len(metadataNames) > maxArchiveEntries {
		return nil, fmt.Errorf("pack: %d files is over the limit of %d per pack", len(sourceFiles), maxArchiveEntries-len(metadataNames))
	}

	// A symbolic link inside the pack directory is bundled as the regular
	// file it points to — as long as that file is inside the pack directory
	// too. One that leads out of it is refused: `mockly pack` (and `publish
	// <dir>`) would otherwise put whatever the link reaches — a key, a
	// credentials file — into a tarball that is about to be published,
	// under an innocent-looking name.
	root, err := filepath.EvalSymlinks(sourceDir)
	if err != nil {
		return nil, fmt.Errorf("pack: %w", err)
	}
	var totalBytes int64
	for _, rel := range sourceFiles {
		resolved, err := filepath.EvalSymlinks(filepath.Join(sourceDir, filepath.FromSlash(rel)))
		if err != nil {
			return nil, fmt.Errorf("pack: cannot bundle %q: %w", rel, err)
		}
		if inside, err := filepath.Rel(root, resolved); err != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) || filepath.IsAbs(inside) {
			return nil, fmt.Errorf("pack: cannot bundle %q: it is, or is reached through, a symbolic link that leads outside the pack directory (to %s); copy the file into the pack instead", rel, resolved)
		}
		fi, err := os.Stat(filepath.Join(sourceDir, filepath.FromSlash(rel)))
		if err != nil {
			return nil, fmt.Errorf("pack: stat %q: %w", rel, err)
		}
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("pack: cannot bundle %q: not a regular file", rel)
		}
		totalBytes += fi.Size()
	}
	if totalBytes > maxUnpackedBytes {
		return nil, fmt.Errorf("pack: the bundled files total %d bytes, over the %d-byte limit per pack", totalBytes, maxUnpackedBytes)
	}

	// Stage exactly the files that will be bundled, and load the config from
	// there as a consumer would: what the author's directory and environment
	// add on top must not be what makes the pack work.
	work, err := os.MkdirTemp("", "mockly-pack-build-")
	if err != nil {
		return nil, fmt.Errorf("pack: %w", err)
	}
	defer os.RemoveAll(work) //nolint:errcheck // best effort
	stage := filepath.Join(work, "stage")
	for _, rel := range sourceFiles {
		dst := filepath.Join(stage, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, fmt.Errorf("pack: staging %q: %w", rel, err)
		}
		if err := copyFile(filepath.Join(sourceDir, filepath.FromSlash(rel)), dst); err != nil {
			return nil, fmt.Errorf("pack: staging %q: %w", rel, err)
		}
	}
	manifest := &Manifest{
		SchemaVersion:    SchemaVersion,
		Name:             ref.Repository(),
		Tag:              ref.Tag,
		Entrypoint:       filepath.ToSlash(entrypoint),
		MocklyMinVersion: pf.MocklyMinVersion,
	}
	label := manifest.Name + ":" + manifest.Tag
	cfg, warnings, err := LoadPackConfig(&CachedPack{Dir: stage, Manifest: manifest}, label)
	if err != nil {
		return nil, notLoadableError(err)
	}
	manifest.Footprint = ComputeFootprint(cfg)
	info := &Info{
		SchemaVersion: SchemaVersion,
		Name:          ref.Repository(),
		Tag:           ref.Tag,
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
		Warnings:   warnings,
	}

	outPath := opts.OutputPath
	switch {
	case opts.DryRun:
		outPath = filepath.Join(work, TarballName)
	case outPath == "":
		if outPath, err = BuildStorePath(ref); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return nil, fmt.Errorf("pack: creating output dir: %w", err)
	}

	// Built from the staged copies: the bytes that were just checked.
	tb, err := writeTarball(outPath, stage, sourceFiles, manifest, info)
	if err == nil && tb.SizeBytes > maxBuiltTarballBytes {
		err = fmt.Errorf("pack: the tarball is %d bytes, over the limit of %d bytes (%d MiB) for a pack; registries and clients refuse anything larger, so bundle less under include: in %s",
			tb.SizeBytes, maxBuiltTarballBytes, maxBuiltTarballBytes>>20, PackFileName)
	}
	if err == nil {
		// Whatever was just written must be something a registry and a
		// client will accept, and a consumer can load: read it back through
		// the same validation and the same loader.
		var built *ArchiveInfo
		if built, err = InspectArchiveFile(outPath); err == nil && built.Tarball.SHA256 != tb.SHA256 {
			err = fmt.Errorf("pack: %s changed while it was being checked", outPath)
		}
		if err != nil {
			err = fmt.Errorf("pack: the built tarball is not a valid pack: %w", err)
		} else {
			_, err = CheckLoadable(outPath)
		}
	}
	if err != nil {
		os.Remove(outPath) //nolint:errcheck,gosec // don't leave an unusable tarball behind
		return nil, err
	}
	if opts.DryRun {
		return result, nil
	}
	result.TarballPath = outPath
	result.Tarball = tb
	return result, nil
}

// describeInexactTag says what a reference has in place of an exact version.
func describeInexactTag(ref Reference) string {
	switch {
	case ref.Tag == "":
		return "no version"
	case ref.IsRange():
		return fmt.Sprintf("the version range %q", ref.Tag)
	}
	return fmt.Sprintf("the tag %q", ref.Tag)
}

// resolveIncludes expands the pack.yaml include allow-list against the source
// directory. Each glob must match at least one regular file (dead-glob/typo
// protection). Returns source-relative slash paths, directories dropped.
func resolveIncludes(sourceDir string, patterns []string, entrypoint string) ([]string, error) {
	fsys := os.DirFS(sourceDir)
	var out []string
	for _, pat := range patterns {
		pat = filepath.ToSlash(pat)
		matches, err := doublestar.Glob(fsys, pat, doublestar.WithFilesOnly())
		if err != nil {
			return nil, fmt.Errorf("pack: invalid include glob %q: %w", pat, err)
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("pack: include glob %q matched no files", pat)
		}
		for _, m := range matches {
			if !validPackPath(m) {
				return nil, fmt.Errorf("pack: cannot bundle %q: file names containing \"..\" are not allowed in packs", m)
			}
		}
		out = append(out, matches...)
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
// hashing the exact bytes written, returning the tarball's sha256 and size.
func writeTarball(outPath, sourceDir string, sourceFiles []string, manifest *Manifest, info *Info) (*TarballInfo, error) {
	f, err := os.Create(outPath)
	if err != nil {
		return nil, fmt.Errorf("pack: creating tarball: %w", err)
	}
	// Only reached on error paths; the success path closes and checks below.
	defer f.Close() //nolint:errcheck

	hasher := sha256.New()
	counter := &countingWriter{}
	gz := gzip.NewWriter(io.MultiWriter(f, hasher, counter))
	tw := tar.NewWriter(gz)

	manifestJSON, err := marshalJSON(manifest)
	if err != nil {
		return nil, err
	}
	infoJSON, err := marshalJSON(info)
	if err != nil {
		return nil, err
	}

	// Per-file checksums over the bundled source files (sha256sum format).
	checksums, sizes, err := buildChecksums(sourceDir, sourceFiles)
	if err != nil {
		return nil, err
	}

	// Metadata first, then source files in sorted order — fully deterministic.
	if err := writeTarBytes(tw, manifestFileName, manifestJSON); err != nil {
		return nil, err
	}
	if err := writeTarBytes(tw, infoFileName, infoJSON); err != nil {
		return nil, err
	}
	for _, rel := range sourceFiles {
		if err := writeTarFile(tw, rel, filepath.Join(sourceDir, filepath.FromSlash(rel)), sizes[rel]); err != nil {
			return nil, err
		}
	}
	if err := writeTarBytes(tw, checksumsFileName, checksums); err != nil {
		return nil, err
	}

	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("pack: finalizing tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("pack: finalizing gzip: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("pack: closing tarball: %w", err)
	}
	return &TarballInfo{SHA256: hex.EncodeToString(hasher.Sum(nil)), SizeBytes: counter.n}, nil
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

// writeTarFile streams one source file into the tarball as a regular-file
// entry with deterministic metadata. size is the size its checksum was taken
// over: a file that changed since then fails the build rather than producing
// a tarball whose checksums don't match.
func writeTarFile(tw *tar.Writer, name, src string, size int64) error {
	f, err := os.Open(src) //nolint:gosec // a file of the pack being built
	if err != nil {
		return fmt.Errorf("pack: reading %q: %w", name, err)
	}
	defer f.Close() //nolint:errcheck // read-only
	hdr := &tar.Header{
		Name:    path.Clean(name),
		Mode:    0o644,
		Size:    size,
		ModTime: fixedModTime,
		Format:  tar.FormatPAX,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("pack: writing tar header for %q: %w", name, err)
	}
	if n, err := io.Copy(tw, f); err != nil || n != size {
		if err == nil {
			err = fmt.Errorf("it changed while being packed (%d bytes, was %d)", n, size)
		}
		return fmt.Errorf("pack: writing tar body for %q: %w", name, err)
	}
	return nil
}

// buildChecksums produces sha256sum-style "<hex>  <relpath>\n" lines for the
// bundled source files, sorted by path, and the size of each file as hashed.
func buildChecksums(sourceDir string, sourceFiles []string) ([]byte, map[string]int64, error) {
	lines := make([]string, 0, len(sourceFiles))
	sizes := make(map[string]int64, len(sourceFiles))
	for _, rel := range sourceFiles {
		sum, n, err := hashFile(filepath.Join(sourceDir, filepath.FromSlash(rel)))
		if err != nil {
			return nil, nil, fmt.Errorf("pack: reading %q for checksum: %w", rel, err)
		}
		sizes[rel] = n
		lines = append(lines, fmt.Sprintf("%s  %s", sum, rel))
	}
	sort.Strings(lines)
	return []byte(strings.Join(lines, "\n") + "\n"), sizes, nil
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
	if size, err = io.Copy(h, f); err != nil {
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
