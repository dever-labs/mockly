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
//     validated. A key of the config files that Mockly does not read, and a
//     value a server does not implement (config.ValidateValues), are errors
//     here, not the warnings they are for a consumer: a published version
//     can't be fixed.
//     The manifest's footprint and the mock summaries are computed from
//     that load;
//   - the finished tarball must be within MaxTarballBytes and is then put
//     through CheckLoadable: extracted and loaded once more, exactly as
//     `mockly start` loads a cached pack.
//
// A dry run does all of it too, into a temporary file.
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
//
// Each source file is read twice: once into the staging directory (its
// digest and size come from that read) and once more after staging, which
// must reproduce both, so a file that changes while it is being packed
// fails the build instead of being bundled half-written.
func Build(sourceDir string, ref Reference, opts BuildOptions) (*BuildResult, error) {
	// ref may have been built by hand rather than parsed.
	if err := validateTag(ref.Tag, ref.String()); err != nil {
		return nil, err
	}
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
	src, err := newSourceTree(sourceDir)
	if err != nil {
		return nil, err
	}
	// (pack.yaml validation has established that entrypoint is relative and
	// does not climb out of the directory with "..".)
	_, isDir, err := src.resolve(filepath.ToSlash(entrypoint))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("pack: entrypoint %q not found in %q", entrypoint, sourceDir)
	case err != nil:
		return nil, fmt.Errorf("pack: entrypoint %q: %w", entrypoint, err)
	case isDir:
		return nil, fmt.Errorf("pack: entrypoint %q is a directory", entrypoint)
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

	// Stage exactly the files that will be bundled, and load the config from
	// there as a consumer would: what the author's directory and environment
	// add on top must not be what makes the pack work. Everything after this
	// reads the staged copies, never the source directory again.
	work, err := os.MkdirTemp("", "mockly-pack-build-")
	if err != nil {
		return nil, fmt.Errorf("pack: %w", err)
	}
	defer os.RemoveAll(work) //nolint:errcheck // best effort
	stage := filepath.Join(work, "stage")
	staged, sums, err := stageFiles(src, stage, files)
	if err != nil {
		return nil, err
	}
	if checksumsHook != nil {
		checksumsHook()
	}
	if err := verifyUnchanged(files, sums); err != nil {
		return nil, err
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
	if err := unknownKeysError(cfg, stage); err != nil {
		return nil, err
	}
	if errs := config.ValidateValues(cfg); len(errs) > 0 {
		msg := fmt.Sprintf("pack: the pack's config has %d unsupported value(s) — a consumer's Mockly would only warn about them, but a published pack can't be fixed, so fix them:", len(errs))
		for _, e := range errs {
			msg += "\n  - " + e.Error()
		}
		return nil, errors.New(msg)
	}
	manifest.Footprint = ComputeFootprint(cfg)
	if stagedHook != nil {
		stagedHook()
	}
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

	// Built from the staged copies: the bytes that were just checked. It is
	// written next to outPath and only renamed into place once it has passed
	// every check, so a failed rebuild leaves the previous tarball as it was.
	tmp, err := createTempUmask(filepath.Dir(outPath), "."+filepath.Base(outPath)+tempMarker+"*")
	if err != nil {
		return nil, fmt.Errorf("pack: creating tarball: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath) //nolint:errcheck // gone after a successful rename
	tb, unpacked, err := writeTarball(tmp, staged, sums, manifest, info)
	if err == nil && buildOutputHook != nil {
		buildOutputHook(tmpPath)
	}
	if err == nil && tb.SizeBytes > maxBuiltTarballBytes {
		err = fmt.Errorf("pack: the tarball is %d bytes, over the limit of %d bytes (%d MiB) for a pack; registries and clients refuse anything larger, so bundle less under include: in %s",
			tb.SizeBytes, maxBuiltTarballBytes, maxBuiltTarballBytes>>20, PackFileName)
	}
	if err == nil {
		// The size of what was actually read, which is what was packed.
		result.TotalBytes = unpacked
		// Whatever was just written must be something a registry and a
		// client will accept, and a consumer can load: read it back through
		// the same validation and the same loader.
		var built *ArchiveInfo
		if built, err = InspectArchiveFile(tmpPath); err == nil && built.Tarball.SHA256 != tb.SHA256 {
			err = fmt.Errorf("pack: %s changed while it was being checked", outPath)
		}
		if err != nil {
			err = fmt.Errorf("pack: the built tarball is not a valid pack: %w", err)
		} else {
			_, err = CheckLoadable(tmpPath)
		}
	}
	if err == nil {
		// (Closed by writeTarball: Windows can't rename an open file.)
		if rerr := os.Rename(tmpPath, outPath); rerr != nil {
			err = fmt.Errorf("pack: writing %s: %w", outPath, rerr)
		}
	}
	if err != nil {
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

// stageFiles copies each source file to its path under stage, hashing what
// it reads, and returns the staged files and the digest and size of each as
// read (by bundled name).
func stageFiles(src *sourceTree, stage string, files []sourceFile) ([]sourceFile, map[string]fileSum, error) {
	staged := make([]sourceFile, 0, len(files))
	sums := make(map[string]fileSum, len(files))
	for _, file := range files {
		dst := filepath.Join(stage, filepath.FromSlash(file.name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return nil, nil, fmt.Errorf("pack: staging %q: %w", file.name, err)
		}
		if openSourceHook != nil {
			openSourceHook(file.name)
		}
		sum, err := copyHashed(src, file, dst)
		if err != nil {
			return nil, nil, fmt.Errorf("pack: staging %q: %w", file.name, err)
		}
		sums[file.name] = sum
		staged = append(staged, sourceFile{name: file.name, path: dst})
	}
	return staged, sums, nil
}

// copyHashed copies the source file to the new file dst as a stream,
// returning the digest and size of the bytes copied.
//
// The file was resolved (every symbolic link on its way vetted) before it is
// opened here, and opening follows whatever the path leads to by then: a
// directory on the way swapped for a link out of the pack in between would
// have the file at the other end bundled. So once it is open, the path is
// resolved again and must still lead, link by vetted link, to the same real
// path, and what is there must be the very file that was opened.
func copyHashed(src *sourceTree, file sourceFile, dst string) (fileSum, error) {
	in, err := os.Open(file.path) //nolint:gosec // a file of the pack being built
	if err != nil {
		return fileSum{}, err
	}
	defer in.Close() //nolint:errcheck // read-only
	if openedSourceHook != nil {
		openedSourceHook(file.name)
	}
	if err := stillTheResolvedFile(src, file, in); err != nil {
		return fileSum{}, err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a private staging copy
	if err != nil {
		return fileSum{}, err
	}
	h := sha256.New()
	n, err := copyStream(io.MultiWriter(out, h), in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fileSum{}, err
	}
	return fileSum{sha256: hex.EncodeToString(h.Sum(nil)), size: n}, nil
}

// stillTheResolvedFile checks that the open file f is the source file as it
// was resolved: resolving its bundled name again gives the same real path,
// and the regular file there (not following a final link) is f itself.
// (Without openat2-style resolution this is a check after the fact, not a
// lock: it closes the window down to an attacker who can swap a directory
// back and forth between these calls.)
func stillTheResolvedFile(src *sourceTree, file sourceFile, f *os.File) error {
	changed := func(why string) error {
		return fmt.Errorf("%q changed while it was being packed (%s)", file.name, why)
	}
	again, _, err := src.resolve(file.name)
	if err != nil {
		return changed(err.Error())
	}
	if again != file.path {
		return changed(fmt.Sprintf("it now resolves to %q, not %q", again, file.path))
	}
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	now, err := os.Lstat(file.path)
	if err != nil {
		return changed(err.Error())
	}
	if !now.Mode().IsRegular() || !os.SameFile(opened, now) {
		return changed("the file that was opened is no longer the one at its path")
	}
	return nil
}

// verifyUnchanged reads each source file once more: it must still be what
// was staged, in size and in content.
func verifyUnchanged(files []sourceFile, sums map[string]fileSum) error {
	for _, file := range files {
		want := sums[file.name]
		sum, n, err := hashFile(file.path)
		switch {
		case err != nil:
			return fmt.Errorf("pack: reading %q: %w", file.name, err)
		case n != want.size:
			return fmt.Errorf("pack: %q changed while it was being packed (its size is no longer %d bytes)", file.name, want.size)
		case sum != want.sha256:
			return fmt.Errorf("pack: %q changed while it was being packed (same size, other content)", file.name)
		}
	}
	return nil
}

// buildOutputHook, if set, is called with the path of the tarball Build has
// just written, before Build validates it. Tests use it to stand in for the
// disk corrupting the file.
var buildOutputHook func(path string)

// checksumsHook, if set, is called between the two reads Build makes of the
// source files (staging, then the check that they are unchanged). Tests use
// it to change a file in that window.
var checksumsHook func()

// openSourceHook, if set, is called with the bundled name of each source
// file just before Build opens it to stage it (after it was resolved). Tests
// use it to swap a directory for a symbolic link in that window.
var openSourceHook func(name string)

// openedSourceHook, if set, is called with the bundled name of each source
// file once Build has opened it, before it checks that what it opened is
// still the resolved file. Tests use it to replace the file in that window.
var openedSourceHook func(name string)

// stagedHook, if set, is called once the staged copies have been checked
// and loaded, before anything is written from them. Tests use it to change
// the source directory after the point where Build stops reading it.
var stagedHook func()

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

// writeTarball streams a reproducible gzip-compressed tar into f (and closes
// it) while hashing the exact bytes written, returning the tarball's sha256
// and size and the total size of the source files as they were read. sums is the
// digest and size of each file (by name) as staged; the CHECKSUMS.sha256
// lines are made from it, and each file read into the tarball must
// reproduce it.
func writeTarball(f *os.File, files []sourceFile, sums map[string]fileSum, manifest *Manifest, info *Info) (*TarballInfo, int64, error) {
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
	checksums := buildChecksums(files, sums)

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
// bundled source files, sorted by path, from their digests in sums. (Readers
// don't depend on the order; it only keeps the file reproducible and easy to
// read.)
func buildChecksums(files []sourceFile, sums map[string]fileSum) []byte {
	names := make([]string, 0, len(files))
	for _, file := range files {
		names = append(names, file.name)
	}
	sort.Strings(names)
	lines := make([]string, 0, len(names))
	for _, name := range names {
		lines = append(lines, fmt.Sprintf("%s  %s", sums[name].sha256, name))
	}
	return []byte(strings.Join(lines, "\n") + "\n")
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

// unknownKeysError refuses a pack whose config files (staged under stage)
// have keys that no config field reads: see config.Config.UnknownKeys.
func unknownKeysError(cfg *config.Config, stage string) error {
	keys := cfg.UnknownKeys()
	if len(keys) == 0 {
		return nil
	}
	msg := fmt.Sprintf("pack: the pack's config has %d key(s) Mockly does not read — misspelt, or at the wrong level; a published pack can't be fixed, so fix or remove them:", len(keys))
	for _, k := range keys {
		if rel, err := filepath.Rel(stage, k.File); err == nil {
			k.File = filepath.ToSlash(rel)
		}
		msg += "\n  - " + k.String()
	}
	return errors.New(msg)
}
