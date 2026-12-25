package pack

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// IndexFileName is the per-pack version list served at
// /v1/packs/{namespace}/{name}/index.json.
const IndexFileName = "index.json"

// Index lists every published version of one pack. Like every other served
// artifact it is host-agnostic (no absolute URLs or registry hostnames), so a
// mirror can re-serve it byte-for-byte under a different host.
type Index struct {
	SchemaVersion int            `json:"schema_version"`
	Name          string         `json:"name"`             // "namespace/name"
	Latest        string         `json:"latest,omitempty"` // highest stable version, else highest prerelease
	Versions      []IndexVersion `json:"versions"`
}

// IndexVersion is one published, immutable version of a pack.
type IndexVersion struct {
	Tag         string    `json:"tag"`
	PublishedAt time.Time `json:"published_at"`
	// SHA256 is the pack.tar.gz digest (hex), letting a reader cross-check a
	// version's manifest without a second round-trip.
	SHA256 string `json:"sha256"`
}

// Tags returns the published tags, in index order.
func (ix *Index) Tags() []string {
	out := make([]string, len(ix.Versions))
	for i, v := range ix.Versions {
		out[i] = v.Tag
	}
	return out
}

// Find returns the entry for tag, or nil.
func (ix *Index) Find(tag string) *IndexVersion {
	for i := range ix.Versions {
		if ix.Versions[i].Tag == tag {
			return &ix.Versions[i]
		}
	}
	return nil
}

// add inserts a version, keeping Versions sorted by publish time (then tag)
// and recomputing Latest.
func (ix *Index) add(v IndexVersion) error {
	ix.Versions = append(ix.Versions, v)
	return ix.normalize()
}

// normalize puts Versions in index order — by publish time, then tag — and
// recomputes Latest from them.
func (ix *Index) normalize() error {
	sort.SliceStable(ix.Versions, func(i, j int) bool {
		a, b := ix.Versions[i], ix.Versions[j]
		if !a.PublishedAt.Equal(b.PublishedAt) {
			return a.PublishedAt.Before(b.PublishedAt)
		}
		return a.Tag < b.Tag
	})
	if len(ix.Versions) == 0 {
		ix.Latest = ""
		return nil
	}
	latest, err := ResolveTag(Reference{Tag: LatestTag}, ix.Tags())
	if err != nil {
		return err
	}
	ix.Latest = latest
	return nil
}

func parseIndex(data []byte) (*Index, error) {
	var ix Index
	if err := json.Unmarshal(data, &ix); err != nil {
		return nil, fmt.Errorf("pack: parsing %s: %w", IndexFileName, err)
	}
	if ix.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("pack: %s has unsupported schema_version %d (expected %d)", IndexFileName, ix.SchemaVersion, SchemaVersion)
	}
	return &ix, nil
}

func parseInfo(data []byte) (*Info, error) {
	var in Info
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, fmt.Errorf("pack: parsing %s: %w", infoFileName, err)
	}
	if in.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("pack: %s has unsupported schema_version %d (expected %d)", infoFileName, in.SchemaVersion, SchemaVersion)
	}
	return &in, nil
}

func parseManifest(data []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("pack: parsing %s: %w", manifestFileName, err)
	}
	if m.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("pack: %s has unsupported schema_version %d (expected %d)", manifestFileName, m.SchemaVersion, SchemaVersion)
	}
	return &m, nil
}
