package pack

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrVersionExists is returned when publishing a tag that is already published
// with different content. Published versions are immutable.
var ErrVersionExists = errors.New("pack: version already published with different content")

// ErrInvalidPack wraps every reason Publish rejects what it was asked to
// publish — the ref or the tarball's content — as opposed to a storage
// failure, so a registry server can answer 400 with the reason rather than
// 500.
var ErrInvalidPack = errors.New("invalid pack")

// Layout is a registry's read path on disk: exactly the files served under
// /v1/packs/..., so any static file server (nginx, S3, a CDN) pointed at Root
// is a working read-only registry:
//
//	<Root>/v1/packs/{namespace}/{name}/index.json
//	<Root>/v1/packs/{namespace}/{name}/{tag}/manifest.json
//	<Root>/v1/packs/{namespace}/{name}/{tag}/info.json
//	<Root>/v1/packs/{namespace}/{name}/{tag}/pack.tar.gz
//
// Nothing written embeds a hostname, so a mirror can serve the same bytes.
type Layout struct {
	Root string
}

func (l Layout) packDir(namespace, name string) string {
	return filepath.Join(l.Root, "v1", "packs", namespace, name)
}

// packLocks serialises writers per pack directory within this process (a
// Layout is a plain value, so the locks live here, keyed by absolute path).
// Two processes writing the same Root are not coordinated: the version
// directory rename keeps each version's files consistent, but concurrent
// index.json rewrites can drop an entry until that version is published again.
var packLocks sync.Map // absolute pack dir -> *sync.Mutex

// lockPack takes the write lock for one pack's directory and returns its
// unlock function.
func lockPack(dir string) func() {
	key := filepath.Clean(dir)
	if abs, err := filepath.Abs(dir); err == nil {
		key = abs
	}
	mu, _ := packLocks.LoadOrStore(key, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

// validatePublishRef checks ref the way ParseReference would have, so a
// hand-built Reference can't name a path outside the pack's directory.
func validatePublishRef(ref Reference) error {
	if !segmentRe.MatchString(ref.Namespace) {
		return fmt.Errorf("pack: invalid namespace %q", truncateForError(ref.Namespace))
	}
	if !segmentRe.MatchString(ref.Name) {
		return fmt.Errorf("pack: invalid name %q", truncateForError(ref.Name))
	}
	if !isSemver(ref.Tag) {
		return fmt.Errorf("pack: publish needs an exact version tag, got %q", truncateForError(ref.Tag))
	}
	return nil
}

// tarballSource is a validated pack.tar.gz that is about to be stored: what
// the inspection of it found, and how to put its bytes at a path inside the
// layout.
type tarballSource struct {
	info *ArchiveInfo
	// place puts the tarball at dst (a path inside a staging directory of
	// the pack). It may move the source there.
	place func(dst string) error
}

// fileSource inspects the tarball at path, streaming, and returns a source
// that moves it into the layout (or copies it, when it is on another
// filesystem).
func fileSource(path string) (*tarballSource, error) {
	info, err := InspectArchiveFile(path)
	if err != nil {
		return nil, err
	}
	return &tarballSource{info: info, place: func(dst string) error {
		if err := os.Rename(path, dst); err != nil {
			if err := copyFile(path, dst); err != nil {
				return err
			}
		}
		// What is stored must be what was validated, not merely what the
		// file holds by now.
		if sum, _, err := hashFile(dst); err != nil {
			return err
		} else if sum != info.Tarball.SHA256 {
			return fmt.Errorf("pack: %s changed while it was being stored (validated sha256 %s, stored %s)", path, info.Tarball.SHA256, sum)
		}
		return nil
	}}, nil
}

// copyFile copies src to a new file dst as a stream.
func copyFile(src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // the caller's file
	if err != nil {
		return err
	}
	defer in.Close()                                                       //nolint:errcheck // read-only
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // served publicly by design
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close() //nolint:errcheck,gosec // already failing
		return err
	}
	return out.Close()
}

// Publish is PublishFile for a tarball held in memory. It exists for tests
// and small tools; a server must not hold uploads in memory and uses
// PublishFile.
func (l Layout) Publish(ref Reference, tarball []byte, publishedAt time.Time) (*Manifest, error) {
	if err := validatePublishRef(ref); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPack, err)
	}
	info, err := InspectArchive(bytes.NewReader(tarball))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPack, err)
	}
	return l.publish(ref, &tarballSource{info: info, place: func(dst string) error {
		return os.WriteFile(dst, tarball, 0o644) //nolint:gosec // served publicly by design
	}}, publishedAt)
}

// PublishFile ingests the built pack.tar.gz at tarballPath as ref (which must
// carry an exact semver tag) without ever loading it: the file is validated
// as a stream (see InspectArchive), its digest computed in the same pass, and
// then moved into place — renamed when it is on the storage filesystem (a
// registry stages uploads under its storage directory for exactly this
// reason), copied otherwise. Memory use is a small constant whatever the
// size of the pack.
//
// wantSHA256, if not empty, is the hex digest the tarball must have — what
// the caller computed while receiving it; a file that no longer matches is
// refused. On success the file at tarballPath may be gone (moved); callers
// remove it afterwards and ignore a not-exist error.
//
// It validates the ref and the archive, checks the bundled manifest and
// info name this ref and fit the size caps clients enforce when reading them,
// and only then writes anything:
//
//  1. manifest.json (with the tarball digest filled in), info.json and
//     pack.tar.gz go into a temporary directory that is fsynced and renamed
//     to {tag}, so a version directory is always complete;
//  2. index.json is rewritten last, atomically, so a reader never sees an
//     index entry whose files aren't there yet.
//
// A crash between the two leaves a version directory the index doesn't list;
// the next publish to the pack — or Reconcile, which a server runs at
// startup — puts it back in the index. The same goes for an index.json that
// is missing, empty or unparseable: it is rebuilt from the version
// directories rather than failing every publish from then on.
//
// The {tag} directory is what makes a version published: re-publishing
// identical bytes is a no-op, and different bytes for an existing tag — or a
// tag differing from an existing one only in letter case, which would be the
// same directory on a case-insensitive filesystem — return ErrVersionExists.
// Everything wrong with the request itself returns ErrInvalidPack.
func (l Layout) PublishFile(ref Reference, tarballPath, wantSHA256 string, publishedAt time.Time) (*Manifest, error) {
	if err := validatePublishRef(ref); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPack, err)
	}
	src, err := fileSource(tarballPath)
	if err != nil {
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			return nil, err // the caller's file could not be read: not the pack's fault
		}
		return nil, fmt.Errorf("%w: %w", ErrInvalidPack, err)
	}
	if wantSHA256 != "" && src.info.Tarball.SHA256 != wantSHA256 {
		// Not ErrInvalidPack: the file is not what the caller received.
		return nil, fmt.Errorf("pack: %s is not the tarball that was received: expected sha256 %s, got %s", tarballPath, wantSHA256, src.info.Tarball.SHA256)
	}
	return l.publish(ref, src, publishedAt)
}

func (l Layout) publish(ref Reference, src *tarballSource, publishedAt time.Time) (*Manifest, error) {
	manifest, manifestJSON, infoJSON, err := servedMetadata(ref, src.info)
	if err != nil {
		return nil, err
	}
	if err := l.store(ref, src, manifestJSON, infoJSON, publishedAt, false); err != nil {
		return nil, err
	}
	return manifest, nil
}

// servedMetadata checks that an inspected tarball is the pack ref names and
// renders the manifest.json and info.json a registry serves for it. Every
// failure wraps ErrInvalidPack.
func servedMetadata(ref Reference, archive *ArchiveInfo) (manifest *Manifest, manifestJSON, infoJSON []byte, err error) {
	bundled, info := archive.Manifest, archive.Info
	if bundled.Name != ref.Repository() || bundled.Tag != ref.Tag {
		return nil, nil, nil, fmt.Errorf("%w: tarball was built as %s:%s, not %s:%s (rebuild with `mockly pack -t %s`)",
			ErrInvalidPack, bundled.Name, bundled.Tag, ref.Repository(), ref.Tag, ref)
	}
	if info.Name != ref.Repository() || info.Tag != ref.Tag {
		return nil, nil, nil, fmt.Errorf("%w: the tarball's %s names %s:%s, not %s:%s",
			ErrInvalidPack, infoFileName, info.Name, info.Tag, ref.Repository(), ref.Tag)
	}
	m := *bundled
	m.Tarball = &TarballInfo{SHA256: archive.Tarball.SHA256, SizeBytes: archive.Tarball.SizeBytes}
	manifestJSON, infoJSON, err = marshalMetadata(&m, info)
	if err != nil {
		return nil, nil, nil, err
	}
	return &m, manifestJSON, infoJSON, nil
}

// CheckPublishable runs, on the tarball at tarballPath, every check a
// registry makes of an upload before it stores it as ref: the reference is
// an exact version, the tarball is a valid pack within the size limits (read
// as a stream), the manifest and the info bundled in it both name ref, and
// the manifest.json and info.json the registry would serve fit what clients
// read. A client runs it before uploading, so that what the registry would
// refuse is refused before 64 MiB have been sent. Failures wrap
// ErrInvalidPack.
func CheckPublishable(ref Reference, tarballPath string) (*ArchiveInfo, error) {
	if err := validatePublishRef(ref); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPack, err)
	}
	archive, err := InspectArchiveFile(tarballPath)
	if err != nil {
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrInvalidPack, err)
	}
	if _, _, _, err := servedMetadata(ref, archive); err != nil {
		return nil, err
	}
	return archive, nil
}

// ImportFile stores a version fetched from another registry (a pull-through
// mirror filling its cache) byte-for-byte, so the served manifest.json keeps
// the digest a client's mockly.lock pinned against the upstream. Like
// PublishFile it never loads the tarball at tarballPath: it is validated as
// a stream and moved (or copied) into place, and may be gone afterwards.
//
// Everything is verified before anything is written: the served manifest and
// info.json must name ref and fit the size caps clients enforce, the tarball
// must have the digest and size the served manifest states and be a valid
// pack, and the manifest bundled in it must say what the served one says
// (the check a client makes before installing it). The version is then
// stored exactly as PublishFile stores one.
//
// Importing an identical version again is a no-op (repairing whatever a
// crash left unwritten); different bytes for a stored tag — tarball or
// served metadata, or a tag differing from a stored one only in letter case
// — return ErrVersionExists.
func (l Layout) ImportFile(ref Reference, manifestRaw, infoRaw []byte, tarballPath string, publishedAt time.Time) error {
	if err := validatePublishRef(ref); err != nil {
		return err
	}
	if len(manifestRaw) > maxManifestBytes {
		return fmt.Errorf("pack: %s for %s is %d bytes, over the %d-byte limit", manifestFileName, ref, len(manifestRaw), maxManifestBytes)
	}
	if len(infoRaw) > maxInfoBytes {
		return fmt.Errorf("pack: %s for %s is %d bytes, over the %d-byte limit", infoFileName, ref, len(infoRaw), maxInfoBytes)
	}
	m, err := parseManifest(manifestRaw)
	if err != nil {
		return err
	}
	if m.Name != ref.Repository() || m.Tag != ref.Tag {
		return fmt.Errorf("pack: manifest names %s:%s, not %s:%s", m.Name, m.Tag, ref.Repository(), ref.Tag)
	}
	if m.Tarball == nil {
		return fmt.Errorf("pack: manifest for %s has no tarball digest", ref)
	}
	if _, err := integrityHex(integrityPrefix + m.Tarball.SHA256); err != nil {
		return fmt.Errorf("pack: manifest for %s: %w", ref, err)
	}
	info, err := parseInfo(infoRaw)
	if err != nil {
		return err
	}
	if info.Name != ref.Repository() || info.Tag != ref.Tag {
		return fmt.Errorf("pack: info.json names %s:%s, not %s:%s", info.Name, info.Tag, ref.Repository(), ref.Tag)
	}
	src, err := fileSource(tarballPath)
	if err != nil {
		return err
	}
	if src.info.Tarball.SHA256 != m.Tarball.SHA256 {
		return fmt.Errorf("pack: integrity mismatch for %s: its manifest states sha256 %s, the tarball is %s", ref, m.Tarball.SHA256, src.info.Tarball.SHA256)
	}
	if m.Tarball.SizeBytes != src.info.Tarball.SizeBytes {
		return fmt.Errorf("pack: manifest for %s states a %d-byte tarball, but it is %d bytes", ref, m.Tarball.SizeBytes, src.info.Tarball.SizeBytes)
	}
	if err := checkBundledManifest(m, src.info.Manifest); err != nil {
		return err
	}
	return l.store(ref, src, manifestRaw, infoRaw, publishedAt, true)
}

// store writes a validated version — its tarball and the manifest.json and
// info.json to serve for it — and lists it in the index, under the pack's
// write lock. exactMetadata says the served metadata is part of the
// version's identity (an import: its bytes are what locks pin), so stored
// metadata that differs is a conflict rather than something to rewrite.
func (l Layout) store(ref Reference, src *tarballSource, manifestJSON, infoJSON []byte, publishedAt time.Time, exactMetadata bool) error {
	digest := src.info.Tarball.SHA256
	dir := l.packDir(ref.Namespace, ref.Name)
	defer lockPack(dir)()

	ix, _, err := l.reconcileLocked(dir, ref.Repository(), true)
	if err != nil {
		return err
	}
	stored, err := storedTag(dir, ix, ref.Tag)
	if err != nil {
		return err
	}
	if stored != "" && stored != ref.Tag {
		return fmt.Errorf("%w: %s collides with the published tag %q (tags may not differ only in letter case)", ErrVersionExists, ref, stored)
	}

	verDir := filepath.Join(dir, ref.Tag)
	metadata := map[string][]byte{manifestFileName: manifestJSON, infoFileName: infoJSON}
	version := IndexVersion{Tag: ref.Tag, PublishedAt: publishedAt.UTC(), SHA256: digest}
	// repair: the directory already holds exactly this tarball, and only
	// whatever a crash left unwritten around it needs completing.
	repair := false
	if stored != "" {
		have, _, err := hashFile(filepath.Join(verDir, TarballName))
		listed := ix.Find(ref.Tag)
		switch {
		case err == nil:
			if have != digest {
				return fmt.Errorf("%w: %s", ErrVersionExists, ref)
			}
			if exactMetadata {
				for name, want := range metadata {
					got, err := os.ReadFile(filepath.Join(verDir, name))
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						return err
					}
					if err == nil && !bytes.Equal(got, want) {
						return fmt.Errorf("%w: %s (stored %s differs)", ErrVersionExists, ref, name)
					}
				}
			}
			repair = true
			version.PublishedAt = fileModTime(filepath.Join(verDir, TarballName), publishedAt)
		case !errors.Is(err, os.ErrNotExist):
			return err
		case listed != nil && listed.SHA256 != digest:
			// The index says this version was published with other content,
			// and that content is gone: a storage fault, not something a
			// publish may paper over with new bytes.
			return fmt.Errorf("pack: registry storage is inconsistent: %s lists %s as sha256 %s but %s is missing",
				IndexFileName, ref.Tag, listed.SHA256, filepath.Join(verDir, TarballName))
		}
		// Otherwise a directory with no tarball in it, or an index entry
		// for exactly these bytes whose files were lost: nothing else was
		// ever served from there, so the version is (re)stored below.
	}

	// Work out the new index before touching the disk, so an index that
	// would outgrow what clients accept fails the publish cleanly.
	indexJSON, err := indexWith(ref, ix, version)
	if err != nil {
		return err
	}
	if repair {
		for name, data := range metadata {
			// Metadata already stored for this very tarball is kept as it
			// is, byte for byte: it is what clients have pinned.
			if !exactMetadata && storedMetadataOK(filepath.Join(verDir, name), digest) {
				continue
			}
			if err := WriteFileAtomic(filepath.Join(verDir, name), data); err != nil {
				return err
			}
		}
	} else if err := l.storeVersion(dir, ref.Tag, src, metadata); err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(dir, IndexFileName), indexJSON)
}

// storedTag returns the spelling under which tag is already stored for the
// pack in dir — as a version directory or an index entry — comparing without
// regard to letter case, or "" if it isn't stored. An exact match wins.
func storedTag(dir string, ix *Index, tag string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	names := ix.Tags()
	for _, e := range entries {
		// Dot-prefixed entries are this package's temp files and directories.
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	var folded string
	for _, name := range names {
		if name == tag {
			return tag, nil
		}
		if strings.EqualFold(name, tag) {
			folded = name
		}
	}
	return folded, nil
}

// storedMetadataOK reports whether the manifest.json or info.json at path
// is already a usable document for the version whose tarball has the given
// digest.
func storedMetadataOK(path, digest string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	if filepath.Base(path) == manifestFileName {
		m, err := parseManifest(data)
		return err == nil && m.Tarball != nil && m.Tarball.SHA256 == digest
	}
	_, err = parseInfo(data)
	return err == nil
}

// fileModTime is path's modification time, or fallback if it can't be read.
func fileModTime(path string, fallback time.Time) time.Time {
	if fi, err := os.Stat(path); err == nil {
		return fi.ModTime().UTC()
	}
	return fallback.UTC()
}

// marshalMetadata renders the manifest.json and info.json a registry serves
// for a version, refusing (with ErrInvalidPack) any that exceed the size a
// client will read: a version nobody can fetch must never be published, since
// its tag can't be reused.
func marshalMetadata(manifest *Manifest, info *Info) (manifestJSON, infoJSON []byte, err error) {
	if manifestJSON, err = marshalJSON(manifest); err != nil {
		return nil, nil, err
	}
	if infoJSON, err = marshalJSON(info); err != nil {
		return nil, nil, err
	}
	if len(manifestJSON) > maxManifestBytes {
		return nil, nil, fmt.Errorf("%w: %s is %d bytes, over the %d-byte limit (its footprint lists too many paths or services; split the pack)",
			ErrInvalidPack, manifestFileName, len(manifestJSON), maxManifestBytes)
	}
	if len(infoJSON) > maxInfoBytes {
		return nil, nil, fmt.Errorf("%w: %s is %d bytes, over the %d-byte limit (too many mocks or too much metadata; split the pack)",
			ErrInvalidPack, infoFileName, len(infoJSON), maxInfoBytes)
	}
	return manifestJSON, infoJSON, nil
}

// indexWith returns index.json with v added to ix (ix itself is updated too).
// An index that would outgrow what clients read is refused with
// ErrInvalidPack: the pack has too many versions, and that is the
// publisher's to fix, not a storage failure.
func indexWith(ref Reference, ix *Index, v IndexVersion) ([]byte, error) {
	if ix.Name == "" {
		ix.Name = ref.Repository()
	}
	if ix.Find(v.Tag) == nil {
		if err := ix.add(v); err != nil {
			return nil, err
		}
	}
	indexJSON, err := marshalJSON(ix)
	if err != nil {
		return nil, err
	}
	if len(indexJSON) > maxIndexBytes {
		return nil, fmt.Errorf("%w: %s for %s would be %d bytes, over the %d-byte limit clients accept (the pack has too many versions)",
			ErrInvalidPack, IndexFileName, ref.Repository(), len(indexJSON), maxIndexBytes)
	}
	return indexJSON, nil
}

// storeVersion writes a version's files into a temporary directory inside
// the pack directory dir, fsyncs them, and renames the directory to tag — so
// {tag}/ either doesn't exist or is complete, even across a crash. Whatever
// was at {tag} before (the caller has established it holds no published
// content) is replaced. The caller holds the pack lock.
func (l Layout) storeVersion(dir, tag string, src *tarballSource, metadata map[string][]byte) error {
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		// Make the new directories themselves durable, up to Root.
		root := filepath.Clean(l.Root)
		for d := filepath.Dir(dir); ; d = filepath.Dir(d) {
			if err := syncDir(d); err != nil {
				return err
			}
			if d == root || d == filepath.Dir(d) {
				break
			}
		}
	}
	removeStaleTemps(dir)
	tmp, err := os.MkdirTemp(dir, "."+tag+tempMarker+"*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp) //nolint:errcheck // gone after a successful rename

	tarball := filepath.Join(tmp, TarballName)
	if err := src.place(tarball); err != nil {
		return err
	}
	// A staged upload is private (0600) and not necessarily on disk yet; a
	// static file server reading the layout as another user needs to get in.
	if err := os.Chmod(tarball, 0o644); err != nil { //nolint:gosec // served publicly by design
		return err
	}
	if err := syncFile(tarball); err != nil {
		return err
	}
	for name, data := range metadata {
		if err := writeFileSync(filepath.Join(tmp, name), data); err != nil {
			return err
		}
	}
	// MkdirTemp creates the directory 0700.
	if err := os.Chmod(tmp, 0o755); err != nil { //nolint:gosec // served publicly by design
		return err
	}
	if err := syncDir(tmp); err != nil {
		return err
	}
	verDir := filepath.Join(dir, tag)
	if err := os.RemoveAll(verDir); err != nil {
		return err
	}
	if err := os.Rename(tmp, verDir); err != nil {
		return err
	}
	return syncDir(dir)
}

// ReadIndex loads a pack's index.json, or an empty index if none exists yet.
// An index that can't be parsed is an error here; Reconcile repairs one.
func (l Layout) ReadIndex(namespace, name string) (*Index, error) {
	data, err := os.ReadFile(filepath.Join(l.packDir(namespace, name), IndexFileName))
	if errors.Is(err, os.ErrNotExist) {
		return &Index{SchemaVersion: SchemaVersion}, nil
	}
	if err != nil {
		return nil, err
	}
	return parseIndex(data)
}

// VersionFile returns the on-disk path of one served file of a version
// (manifest.json, info.json or pack.tar.gz), or of index.json when tag is
// empty. ref's segments must already be validated (see NewReference).
func (l Layout) VersionFile(ref Reference, tag, file string) string {
	if tag == "" {
		return filepath.Join(l.packDir(ref.Namespace, ref.Name), IndexFileName)
	}
	return filepath.Join(l.packDir(ref.Namespace, ref.Name), tag, file)
}

// IndexSummary is one pack's search/browse entry in a registry, taken from
// its index and its latest version. (PackSummary is what a pack contributed
// to a merged config; this is what a registry lists.)
type IndexSummary struct {
	Name        string    `json:"name"`
	Latest      string    `json:"latest"`
	PublishedAt time.Time `json:"published_at"`
	Versions    int       `json:"versions"`
	Description string    `json:"description,omitempty"`
	License     string    `json:"license,omitempty"`
	Owner       string    `json:"owner,omitempty"`
	Tags        []string  `json:"tags,omitempty"`
	Protocols   []string  `json:"protocols,omitempty"`
}

// Summaries lists every pack stored in the layout, sorted by name. Packs
// whose files can't be read are skipped (a half-written or foreign
// directory must not break browsing the rest).
func (l Layout) Summaries() ([]IndexSummary, error) {
	matches, err := filepath.Glob(filepath.Join(l.Root, "v1", "packs", "*", "*", IndexFileName))
	if err != nil {
		return nil, err
	}
	var out []IndexSummary
	for _, indexPath := range matches {
		if s, ok := summarize(filepath.Dir(indexPath)); ok {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Summary is the Summaries entry of one pack, and false if the pack has no
// readable index or no versions. It costs three small file reads, so a
// registry can refresh one entry after a publish instead of listing
// everything again.
func (l Layout) Summary(namespace, name string) (IndexSummary, bool) {
	return summarize(l.packDir(namespace, name))
}

func summarize(dir string) (IndexSummary, bool) {
	data, err := os.ReadFile(filepath.Join(dir, IndexFileName))
	if err != nil {
		return IndexSummary{}, false
	}
	ix, err := parseIndex(data)
	if err != nil || ix.Latest == "" {
		return IndexSummary{}, false
	}
	latest := ix.Find(ix.Latest)
	if latest == nil {
		return IndexSummary{}, false
	}
	verDir := filepath.Join(dir, ix.Latest)
	s := IndexSummary{Name: ix.Name, Latest: ix.Latest, PublishedAt: latest.PublishedAt, Versions: len(ix.Versions)}
	if raw, err := os.ReadFile(filepath.Join(verDir, infoFileName)); err == nil {
		if info, err := parseInfo(raw); err == nil {
			s.Description, s.License, s.Owner, s.Tags = info.Description, info.License, info.Owner, info.Tags
		}
	}
	if raw, err := os.ReadFile(filepath.Join(verDir, manifestFileName)); err == nil {
		if m, err := parseManifest(raw); err == nil {
			s.Protocols = sortedProtocols(m.Footprint)
		}
	}
	return s, true
}
