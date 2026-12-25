package pack

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
		return fmt.Errorf("pack: invalid namespace %q", ref.Namespace)
	}
	if !segmentRe.MatchString(ref.Name) {
		return fmt.Errorf("pack: invalid name %q", ref.Name)
	}
	if !isSemver(ref.Tag) {
		return fmt.Errorf("pack: publish needs an exact version tag, got %q", ref.Tag)
	}
	return nil
}

// Publish ingests a built pack.tar.gz as ref (which must carry an exact semver
// tag). It validates the ref and the archive, checks the bundled manifest and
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
// publishing the same bytes again repairs the index.
//
// The {tag} directory is what makes a version published: re-publishing
// identical bytes is a no-op, and different bytes for an existing tag — or a
// tag differing from an existing one only in letter case, which would be the
// same directory on a case-insensitive filesystem — return ErrVersionExists.
// Everything wrong with the request itself returns ErrInvalidPack.
func (l Layout) Publish(ref Reference, tarball []byte, publishedAt time.Time) (*Manifest, error) {
	if err := validatePublishRef(ref); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPack, err)
	}
	sum := sha256.Sum256(tarball)
	digest := hex.EncodeToString(sum[:])

	dir := l.packDir(ref.Namespace, ref.Name)
	defer lockPack(dir)()

	ix, err := l.readIndex(ref.Namespace, ref.Name)
	if err != nil {
		return nil, err
	}
	stored, err := storedTag(dir, ix, ref.Tag)
	if err != nil {
		return nil, err
	}
	if stored != "" && stored != ref.Tag {
		return nil, fmt.Errorf("%w: %s collides with the published tag %q (tags may not differ only in letter case)", ErrVersionExists, ref, stored)
	}

	verDir := filepath.Join(dir, ref.Tag)
	// repair: the directory already holds exactly this tarball, and only
	// whatever a crash left unwritten around it needs completing.
	repair := false
	if stored != "" {
		have, err := os.ReadFile(filepath.Join(verDir, TarballName))
		switch {
		case err == nil:
			if !bytes.Equal(have, tarball) {
				return nil, fmt.Errorf("%w: %s", ErrVersionExists, ref)
			}
			repair = true
		case !errors.Is(err, os.ErrNotExist):
			return nil, err
		case ix.Find(ref.Tag) != nil:
			return nil, fmt.Errorf("pack: registry storage is inconsistent: %s lists %s but %s is missing",
				IndexFileName, ref.Tag, filepath.Join(verDir, TarballName))
		}
		// Otherwise a directory with no tarball in it: nothing was ever
		// served from there, so it is replaced below.
	}
	if repair {
		if m := readVersionManifest(verDir, digest); m != nil {
			// Complete; at most the index entry is missing.
			if ix.Find(ref.Tag) == nil {
				v := IndexVersion{Tag: ref.Tag, PublishedAt: fileModTime(filepath.Join(verDir, TarballName), publishedAt), SHA256: digest}
				if err := l.addToIndex(ref, ix, v); err != nil {
					return nil, err
				}
			}
			return m, nil
		}
	}

	archive, err := ReadArchive(tarball)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPack, err)
	}
	if archive.Manifest.Name != ref.Repository() || archive.Manifest.Tag != ref.Tag {
		return nil, fmt.Errorf("%w: tarball was built as %s:%s, not %s:%s (rebuild with `mockly pack -t %s`)",
			ErrInvalidPack, archive.Manifest.Name, archive.Manifest.Tag, ref.Repository(), ref.Tag, ref)
	}
	if archive.Info.Name != ref.Repository() || archive.Info.Tag != ref.Tag {
		return nil, fmt.Errorf("%w: the tarball's %s names %s:%s, not %s:%s",
			ErrInvalidPack, infoFileName, archive.Info.Name, archive.Info.Tag, ref.Repository(), ref.Tag)
	}

	manifest := *archive.Manifest
	manifest.Tarball = &TarballInfo{SHA256: digest, SizeBytes: int64(len(tarball))}
	manifestJSON, infoJSON, err := marshalMetadata(&manifest, archive.Info)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{
		TarballName:      tarball,
		manifestFileName: manifestJSON,
		infoFileName:     infoJSON,
	}

	// Work out the new index before touching the disk, so an index that
	// would outgrow what clients accept fails the publish cleanly.
	version := IndexVersion{Tag: ref.Tag, PublishedAt: publishedAt.UTC(), SHA256: digest}
	if repair {
		version.PublishedAt = fileModTime(filepath.Join(verDir, TarballName), publishedAt)
	}
	indexJSON, err := indexWith(ref, ix, version)
	if err != nil {
		return nil, err
	}

	if repair {
		for name, data := range files {
			if err := writeFileAtomic(filepath.Join(verDir, name), data); err != nil {
				return nil, err
			}
		}
	} else if err := l.storeVersion(dir, ref.Tag, files); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(filepath.Join(dir, IndexFileName), indexJSON); err != nil {
		return nil, err
	}
	return &manifest, nil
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

// readVersionManifest returns the served manifest of a complete version
// directory holding the tarball with the given digest, or nil if any of its
// metadata is missing or doesn't belong to that tarball.
func readVersionManifest(verDir, digest string) *Manifest {
	if _, err := os.Stat(filepath.Join(verDir, infoFileName)); err != nil {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(verDir, manifestFileName))
	if err != nil {
		return nil
	}
	m, err := parseManifest(data)
	if err != nil || m.Tarball == nil || m.Tarball.SHA256 != digest {
		return nil
	}
	return m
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
		return nil, fmt.Errorf("pack: %s for %s would be %d bytes, over the %d-byte limit clients accept", IndexFileName, ref.Repository(), len(indexJSON), maxIndexBytes)
	}
	return indexJSON, nil
}

// addToIndex records v in ix and rewrites index.json atomically.
func (l Layout) addToIndex(ref Reference, ix *Index, v IndexVersion) error {
	indexJSON, err := indexWith(ref, ix, v)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(l.packDir(ref.Namespace, ref.Name), IndexFileName), indexJSON)
}

// storeVersion writes a version's files into a temporary directory inside
// the pack directory dir, fsyncs them, and renames the directory to tag — so
// {tag}/ either doesn't exist or is complete, even across a crash. Whatever
// was at {tag} before (the caller has established it holds no published
// content) is replaced. The caller holds the pack lock.
func (l Layout) storeVersion(dir, tag string, files map[string][]byte) error {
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
	for name, data := range files {
		if err := writeFileSync(filepath.Join(tmp, name), data); err != nil {
			return err
		}
	}
	// MkdirTemp creates the directory 0700; a static file server reading the
	// layout as another user needs to get in.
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

// readIndex loads a pack's index.json, or an empty index if none exists yet.
func (l Layout) readIndex(namespace, name string) (*Index, error) {
	data, err := os.ReadFile(filepath.Join(l.packDir(namespace, name), IndexFileName))
	if errors.Is(err, os.ErrNotExist) {
		return &Index{SchemaVersion: SchemaVersion}, nil
	}
	if err != nil {
		return nil, err
	}
	return parseIndex(data)
}

// writeFileAtomic writes data to a temp file beside path and renames it into
// place, so readers never observe a partially written file.
func writeFileAtomic(path string, data []byte) error {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return nil
	}
	return WriteFileAtomic(path, data)
}
