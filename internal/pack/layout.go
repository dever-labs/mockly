package pack

import (
	"bytes"
	"context"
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

// packLockName is the lock file in a pack's directory that every writer of
// the pack holds (flock / LockFileEx) while it works: publish, import and
// reconcile, in this process or any other using the same storage. It is
// never deleted. (A static file server pointed at the layout would serve it
// as an empty, owner-readable dot-file; it is not part of the read path.)
const packLockName = ".publish.lock"

// packLocks serialises writers per pack directory within this process (a
// Layout is a plain value, so the locks live here). They are keyed by the
// directory's real path, so two Layouts whose Roots are different spellings
// of one directory — one through a symlink — share them. The file lock
// taken after it is what coordinates separate processes; this mutex only
// spares goroutines of one process from polling for it.
var packLocks sync.Map // real pack dir -> *sync.Mutex

// lockPack takes the write lock of the pack directory dir, which must
// exist, and returns the function releasing it: first the in-process mutex,
// then the cross-process file lock. Holding it, a writer may assume nothing
// else changes the pack: what it read stays true until it is done.
func lockPack(dir string) (unlock func(), err error) {
	key := filepath.Clean(dir)
	if abs, err := filepath.Abs(dir); err == nil {
		key = abs
	}
	if real, err := filepath.EvalSymlinks(key); err == nil {
		key = real
	}
	mu, _ := packLocks.LoadOrStore(key, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	lock, err := AcquireFileLock(context.Background(), filepath.Join(key, packLockName))
	if err != nil {
		mu.(*sync.Mutex).Unlock()
		return nil, fmt.Errorf("pack: locking %s: %w", dir, err)
	}
	return func() {
		lock.Unlock() //nolint:errcheck,gosec // nothing to do about a failed unlock
		mu.(*sync.Mutex).Unlock()
	}, nil
}

// layoutHook, if set, is called at named points of a store ("place": the
// tarball is about to be put into the staging directory; "rename": the
// staging directory is about to become the version directory at path).
// Tests use it to do what another, uncoordinated writer or a failing disk
// would do at that moment.
var layoutHook func(point, path string)

// layoutRename moves a staged tarball into the layout; a variable so a test
// can make it fail the way a staging area on another filesystem does.
var layoutRename = os.Rename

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
		if why := tagProblem(ref.Tag); why != "" && len(ref.Tag) <= maxTagLen {
			return fmt.Errorf("pack: invalid version tag %q: %s", ref.Tag, why)
		}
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
		if layoutHook != nil {
			layoutHook("place", path)
		}
		if err := layoutRename(path, dst); err != nil {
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

// errVersionOccupied reports that a version directory with a tarball in it
// appeared where one was about to be put.
var errVersionOccupied = errors.New("version directory is occupied")

// store writes a validated version — its tarball and the manifest.json and
// info.json to serve for it — and lists it in the index, under the pack's
// write lock. exactMetadata says the served metadata is part of the
// version's identity (an import: its bytes are what locks pin), so stored
// metadata that differs is a conflict rather than something to rewrite.
func (l Layout) store(ref Reference, src *tarballSource, manifestJSON, infoJSON []byte, publishedAt time.Time, exactMetadata bool) error {
	dir := l.packDir(ref.Namespace, ref.Name)
	if err := l.ensurePackDir(dir); err != nil {
		return err
	}
	unlock, err := lockPack(dir)
	if err != nil {
		return err
	}
	defer unlock()
	// The lock makes one pass enough between writers that take it. A
	// version directory that shows up anyway (a writer that does not, or an
	// operator's cp) sends the store back to the top, where it is compared
	// like any stored version: the same bytes are a no-op, others a
	// conflict. It is never removed to make room.
	for attempt := 0; ; attempt++ {
		err := l.storeLocked(dir, ref, src, manifestJSON, infoJSON, publishedAt, exactMetadata)
		if !errors.Is(err, errVersionOccupied) || attempt > 0 {
			return err
		}
	}
}

func (l Layout) storeLocked(dir string, ref Reference, src *tarballSource, manifestJSON, infoJSON []byte, publishedAt time.Time, exactMetadata bool) error {
	digest := src.info.Tarball.SHA256
	ix, _, err := l.reconcileLocked(dir, ref.Repository(), true)
	if errors.Is(err, errIndexFull) {
		return fmt.Errorf("%w: %w", ErrInvalidPack, err)
	}
	if err != nil {
		return err
	}
	stored, err := storedTag(dir, ix, ref.Tag)
	if err != nil {
		return err
	}
	if v := ix.Find(stored); stored != "" && v != nil && v.Removed {
		return &RemovedError{Ref: ref.Repository() + ":" + stored, Reason: v.YankedReason}
	}
	if stored != "" && stored != ref.Tag {
		return fmt.Errorf("%w: %s collides with the published tag %q (tags may not differ only in letter case)", ErrVersionExists, ref, stored)
	}

	verDir := filepath.Join(dir, ref.Tag)
	metadata := map[string][]byte{manifestFileName: manifestJSON, infoFileName: infoJSON}
	version := IndexVersion{Tag: ref.Tag, PublishedAt: publishedAt.UTC(), SHA256: digest}
	// repair: the directory already holds exactly this tarball, and only
	// whatever a crash left unwritten (or damaged) around it needs
	// completing.
	repair := false
	// restore: the stored tarball is damaged (it is not what the index
	// records as published) and these bytes are the published ones, so
	// they replace it.
	restore := false
	if stored != "" {
		have, _, err := hashFile(filepath.Join(verDir, TarballName))
		listed := ix.Find(ref.Tag)
		switch {
		case err == nil:
			if have != digest {
				if listed == nil || listed.SHA256 != digest {
					return fmt.Errorf("%w: %s", ErrVersionExists, ref)
				}
				restore = true
			} else if listed != nil && listed.SHA256 != digest && !storedMetadataOK(filepath.Join(verDir, manifestFileName), digest) {
				// The stored tarball is these bytes, but neither the index
				// nor the stored manifest says they were published: they
				// are the damage, not the version.
				return fmt.Errorf("%w: %s", ErrVersionExists, ref)
			}
			if exactMetadata {
				for name, want := range metadata {
					path := filepath.Join(verDir, name)
					// (want is within the document's size cap; a stored
					// file over it is not this document.)
					got, err := readCapped(path, int64(len(want)))
					if errors.Is(err, errFileTooLarge) {
						got, err = nil, nil
					}
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						return err
					}
					// A stored document that says something else is a
					// conflict. One that is missing or is not a usable
					// document at all (a write cut short) is damage, and
					// is repaired exactly as PublishFile repairs it.
					if err == nil && !bytes.Equal(got, want) && storedMetadataOK(path, digest) {
						return fmt.Errorf("%w: %s (stored %s differs)", ErrVersionExists, ref, name)
					}
				}
			}
			repair = true
			version.PublishedAt = fileModTime(filepath.Join(verDir, TarballName), publishedAt)
			if listed != nil && listed.SHA256 != digest {
				// The directory is the truth (it is what gets served, and
				// what was just compared); an index that says otherwise is
				// corrected.
				listed.SHA256 = digest
			}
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
	if restore {
		if err := replaceTarball(dir, ref.Tag, src); err != nil {
			return err
		}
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

// replaceTarball puts src's bytes in place of the stored tarball of tag in
// the pack directory dir: staged next to the version directory, synced, and
// renamed over the old file, so a reader sees the old file or the new one,
// never part of either. The caller holds the pack lock.
func replaceTarball(dir, tag string, src *tarballSource) error {
	removeStaleTemps(dir)
	tmpDir, err := os.MkdirTemp(dir, "."+tag+tempMarker+"*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir) //nolint:errcheck // empty after a successful rename
	tmp := filepath.Join(tmpDir, TarballName)
	if err := src.place(tmp); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil { //nolint:gosec // served publicly by design
		return err
	}
	if err := syncFile(tmp); err != nil {
		return err
	}
	verDir := filepath.Join(dir, tag)
	if err := os.Rename(tmp, filepath.Join(verDir, TarballName)); err != nil {
		return err
	}
	return syncDir(verDir)
}

// ensurePackDir creates the pack directory dir if need be, making the new
// directories themselves durable, up to Root.
func (l Layout) ensurePackDir(dir string) error {
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	root := filepath.Clean(l.Root)
	for d := filepath.Dir(dir); ; d = filepath.Dir(d) {
		if err := syncDir(d); err != nil {
			return err
		}
		if d == root || d == filepath.Dir(d) {
			return nil
		}
	}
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
	if filepath.Base(path) == manifestFileName {
		data, err := readCapped(path, maxManifestBytes)
		if err != nil {
			return false
		}
		m, err := parseManifest(data)
		return err == nil && m.Tarball != nil && m.Tarball.SHA256 == digest
	}
	data, err := readCapped(path, maxInfoBytes)
	if err != nil {
		return false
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
// client will read or the limits it reads them with: a version nobody can
// fetch must never be published, since its tag can't be reused. Build runs
// the same check, so an author finds out when packing.
//
// manifest and info are documents that were themselves read with those
// limits (or that Build derived from a config), so what is rendered here is
// bounded; the size of their strings once escaped is checked before
// rendering (see marshalBounded).
func marshalMetadata(manifest *Manifest, info *Info) (manifestJSON, infoJSON []byte, err error) {
	if manifestJSON, err = marshalBounded(manifestFileName, manifest, maxManifestBytes, manifest.escapedSize()); err != nil {
		return nil, nil, err
	}
	if infoJSON, err = marshalBounded(infoFileName, info, maxInfoBytes, info.escapedSize()); err != nil {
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
	if _, err := parseManifest(manifestJSON); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrInvalidPack, err)
	}
	if _, err := parseInfo(infoJSON); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrInvalidPack, err)
	}
	return manifestJSON, infoJSON, nil
}

// indexWith returns index.json with v added to ix (ix itself is updated too).
// An index that would list more versions than clients read is refused with
// ErrInvalidPack: the pack has too many versions, and that is the
// publisher's to fix, not a storage failure. (maxIndexVersions entries with
// the longest tags are under 3 MiB, so the count is what bounds the size:
// an index within it is always within maxIndexBytes.)
func indexWith(ref Reference, ix *Index, v IndexVersion) ([]byte, error) {
	if ix.Name == "" {
		ix.Name = ref.Repository()
	}
	if ix.Find(v.Tag) == nil {
		if len(ix.Versions) >= maxIndexVersions {
			return nil, fmt.Errorf("%w: %s already has %d versions, the most an %s may list (the pack has too many versions)", ErrInvalidPack, ref.Repository(), maxIndexVersions, IndexFileName)
		}
		if err := ix.add(v); err != nil {
			return nil, err
		}
	}
	return marshalJSON(ix)
}

// storeVersion writes a version's files into a temporary directory inside
// the pack directory dir, fsyncs them, and renames the directory to tag — so
// {tag}/ either doesn't exist or is complete, even across a crash. The
// caller holds the pack lock and has established that {tag} holds no
// published content.
//
// Nothing that holds a tarball is ever removed to make room: if such a
// directory is in the way at the moment of the rename, errVersionOccupied
// is returned and the caller compares the version like any stored one. A
// leftover without a tarball (an interrupted write of an older layout, an
// empty directory) is moved aside first and deleted afterwards.
func (l Layout) storeVersion(dir, tag string, src *tarballSource, metadata map[string][]byte) error {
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
	if layoutHook != nil {
		layoutHook("rename", verDir)
	}
	if err := renameVersionDir(tmp, verDir); err != nil {
		return err
	}
	return syncDir(dir)
}

// renameVersionDir renames the complete staging directory tmp to verDir. A
// rename onto an existing directory only succeeds, where it succeeds at
// all, if that directory is empty; when something is in the way it is
// either a directory holding a tarball (errVersionOccupied) or a leftover,
// which is moved aside — never deleted in place — before one more try.
func renameVersionDir(tmp, verDir string) error {
	err := os.Rename(tmp, verDir)
	if err == nil {
		return nil
	}
	if _, serr := os.Lstat(verDir); serr != nil {
		return err // nothing in the way: the rename failed for its own reasons
	}
	if _, serr := os.Lstat(filepath.Join(verDir, TarballName)); serr == nil {
		return errVersionOccupied
	}
	aside := tmp + ".old"
	if err := os.Rename(verDir, aside); err != nil {
		return err
	}
	defer os.RemoveAll(aside) //nolint:errcheck // a leftover is a stale temp
	if err := os.Rename(tmp, verDir); err != nil {
		if _, serr := os.Lstat(filepath.Join(verDir, TarballName)); serr == nil {
			return errVersionOccupied
		}
		return err
	}
	return nil
}

// ReadIndex loads a pack's index.json, or an empty index if none exists yet.
// An index that can't be parsed is an error here; Reconcile repairs one.
func (l Layout) ReadIndex(namespace, name string) (*Index, error) {
	data, err := readCapped(filepath.Join(l.packDir(namespace, name), IndexFileName), maxIndexBytes)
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
	// Deprecated is the pack's deprecation message, when it is deprecated.
	Deprecated string `json:"deprecated,omitempty"`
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
		// (No latest: nothing published, or every version yanked.)
		return IndexSummary{}, false
	}
	latest := ix.Find(ix.Latest)
	if latest == nil {
		return IndexSummary{}, false
	}
	verDir := filepath.Join(dir, ix.Latest)
	s := IndexSummary{Name: ix.Name, Latest: ix.Latest, PublishedAt: latest.PublishedAt, Versions: len(ix.Versions)}
	if ix.Deprecated != nil {
		s.Deprecated = ix.Deprecated.Message
		if s.Deprecated == "" {
			s.Deprecated = "deprecated"
		}
	}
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
