package pack

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// ErrVersionExists is returned when publishing a tag that is already published
// with different content. Published versions are immutable.
var ErrVersionExists = errors.New("pack: version already published with different content")

// ErrInvalidPack wraps every reason Publish rejects an uploaded tarball's
// content (as opposed to a storage failure), so a registry server can answer
// 400 with the reason rather than 500.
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

// Publish ingests a built pack.tar.gz as ref (which must carry an exact semver
// tag). It validates the archive, checks the bundled manifest names this
// ref, then writes manifest.json (with the tarball digest filled in),
// info.json and pack.tar.gz, and finally adds the version to index.json —
// last, so a reader never sees an index entry whose files aren't there yet.
//
// Re-publishing identical bytes is a no-op; different bytes for an existing
// tag return ErrVersionExists.
func (l Layout) Publish(ref Reference, tarball []byte, publishedAt time.Time) (*Manifest, error) {
	if !ref.IsExact() {
		return nil, fmt.Errorf("pack: publish needs an exact version tag, got %q", ref.Tag)
	}
	sum := sha256.Sum256(tarball)
	digest := hex.EncodeToString(sum[:])

	dir := l.packDir(ref.Namespace, ref.Name)
	ix, err := l.ReadIndex(ref.Namespace, ref.Name)
	if err != nil {
		return nil, err
	}
	if existing := ix.Find(ref.Tag); existing != nil {
		if existing.SHA256 != digest {
			return nil, fmt.Errorf("%w: %s", ErrVersionExists, ref)
		}
		data, err := os.ReadFile(filepath.Join(dir, ref.Tag, manifestFileName))
		if err != nil {
			return nil, err
		}
		return parseManifest(data)
	}

	archive, err := ReadArchive(tarball)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPack, err)
	}
	if archive.Manifest.Name != ref.Repository() || archive.Manifest.Tag != ref.Tag {
		return nil, fmt.Errorf("%w: tarball was built as %s:%s, not %s:%s (rebuild with `mockly pack -t %s`)",
			ErrInvalidPack, archive.Manifest.Name, archive.Manifest.Tag, ref.Repository(), ref.Tag, ref)
	}

	manifest := *archive.Manifest
	manifest.Tarball = &TarballInfo{SHA256: digest, SizeBytes: int64(len(tarball))}
	manifestJSON, err := marshalJSON(&manifest)
	if err != nil {
		return nil, err
	}
	infoJSON, err := marshalJSON(archive.Info)
	if err != nil {
		return nil, err
	}

	verDir := filepath.Join(dir, ref.Tag)
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		return nil, err
	}
	for name, data := range map[string][]byte{
		TarballName:      tarball,
		manifestFileName: manifestJSON,
		infoFileName:     infoJSON,
	} {
		if err := writeFileAtomic(filepath.Join(verDir, name), data); err != nil {
			return nil, err
		}
	}

	if err := l.addToIndex(ref, ix, IndexVersion{Tag: ref.Tag, PublishedAt: publishedAt.UTC(), SHA256: digest}); err != nil {
		return nil, err
	}
	return &manifest, nil
}

// Import stores a version fetched from another registry (a pull-through
// mirror filling its cache) byte-for-byte, so the served manifest.json keeps
// the digest a client's mockly.lock pinned against the upstream. Everything
// is verified before anything is written: both manifests and info.json must
// name ref, and the tarball must match the served manifest's digest and be a
// valid pack. Importing an identical version again is a no-op; a different
// tarball for a stored tag returns ErrVersionExists.
func (l Layout) Import(ref Reference, manifestRaw, infoRaw, tarball []byte, publishedAt time.Time) error {
	if !ref.IsExact() {
		return fmt.Errorf("pack: import needs an exact version tag, got %q", ref.Tag)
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
	if err := VerifyIntegrity(tarball, "sha256-"+m.Tarball.SHA256); err != nil {
		return err
	}
	info, err := parseInfo(infoRaw)
	if err != nil {
		return err
	}
	if info.Name != ref.Repository() || info.Tag != ref.Tag {
		return fmt.Errorf("pack: info.json names %s:%s, not %s:%s", info.Name, info.Tag, ref.Repository(), ref.Tag)
	}
	archive, err := ReadArchive(tarball)
	if err != nil {
		return err
	}
	if archive.Manifest.Name != ref.Repository() || archive.Manifest.Tag != ref.Tag {
		return fmt.Errorf("pack: tarball was built as %s:%s, not %s:%s",
			archive.Manifest.Name, archive.Manifest.Tag, ref.Repository(), ref.Tag)
	}

	ix, err := l.ReadIndex(ref.Namespace, ref.Name)
	if err != nil {
		return err
	}
	if existing := ix.Find(ref.Tag); existing != nil {
		if existing.SHA256 != m.Tarball.SHA256 {
			return fmt.Errorf("%w: %s", ErrVersionExists, ref)
		}
		return nil
	}

	verDir := filepath.Join(l.packDir(ref.Namespace, ref.Name), ref.Tag)
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		return err
	}
	for name, data := range map[string][]byte{
		TarballName:      tarball,
		manifestFileName: manifestRaw,
		infoFileName:     infoRaw,
	} {
		if err := writeFileAtomic(filepath.Join(verDir, name), data); err != nil {
			return err
		}
	}
	return l.addToIndex(ref, ix, IndexVersion{Tag: ref.Tag, PublishedAt: publishedAt.UTC(), SHA256: m.Tarball.SHA256})
}

// addToIndex records v in ix and rewrites index.json. It runs after the
// version's files are in place, so a reader never sees an index entry whose
// files aren't there yet.
func (l Layout) addToIndex(ref Reference, ix *Index, v IndexVersion) error {
	if ix.Name == "" {
		ix.Name = ref.Repository()
	}
	if err := ix.add(v); err != nil {
		return err
	}
	indexJSON, err := marshalJSON(ix)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(l.packDir(ref.Namespace, ref.Name), IndexFileName), indexJSON)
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

// PackSummary is one pack's search/browse entry, taken from its latest
// version.
type PackSummary struct {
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
func (l Layout) Summaries() ([]PackSummary, error) {
	matches, err := filepath.Glob(filepath.Join(l.Root, "v1", "packs", "*", "*", IndexFileName))
	if err != nil {
		return nil, err
	}
	var out []PackSummary
	for _, indexPath := range matches {
		data, err := os.ReadFile(indexPath)
		if err != nil {
			continue
		}
		ix, err := parseIndex(data)
		if err != nil || ix.Latest == "" {
			continue
		}
		latest := ix.Find(ix.Latest)
		if latest == nil {
			continue
		}
		verDir := filepath.Join(filepath.Dir(indexPath), ix.Latest)
		s := PackSummary{Name: ix.Name, Latest: ix.Latest, PublishedAt: latest.PublishedAt, Versions: len(ix.Versions)}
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
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ReadIndex loads a pack's index.json, or an empty index if none exists yet.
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

// writeFileAtomic writes data to a temp file beside path and renames it into
// place, so readers never observe a partially written file.
func writeFileAtomic(path string, data []byte) error {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after a successful rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close() //nolint:errcheck,gosec // already failing
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
