package pack

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ErrVersionExists is returned when publishing a tag that is already published
// with different content. Published versions are immutable.
var ErrVersionExists = errors.New("pack: version already published with different content")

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
	ix, err := l.readIndex(ref.Namespace, ref.Name)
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
		return nil, err
	}
	if archive.Manifest.Name != ref.Repository() || archive.Manifest.Tag != ref.Tag {
		return nil, fmt.Errorf("pack: tarball was built as %s:%s, not %s:%s (rebuild with `mockly pack -t %s`)",
			archive.Manifest.Name, archive.Manifest.Tag, ref.Repository(), ref.Tag, ref)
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

	if ix.Name == "" {
		ix.Name = ref.Repository()
	}
	if err := ix.add(IndexVersion{Tag: ref.Tag, PublishedAt: publishedAt.UTC(), SHA256: digest}); err != nil {
		return nil, err
	}
	indexJSON, err := marshalJSON(ix)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(filepath.Join(dir, IndexFileName), indexJSON); err != nil {
		return nil, err
	}
	return &manifest, nil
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
