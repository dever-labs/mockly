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

// MergeIndex combines a registry's own index with an upstream one (a
// pull-through mirror). Versions stored locally win on a tag collision; the
// rest come from upstream. Either side may be nil. The result is sorted and
// its "latest" resolved once, at the end, so merging costs O(n log n) in the
// number of versions (an upstream pack with thousands of versions is merged
// in milliseconds, not seconds).
func MergeIndex(local, upstream *Index) (*Index, error) {
	out := &Index{SchemaVersion: SchemaVersion}
	n := 0
	for _, ix := range []*Index{local, upstream} {
		if ix != nil {
			n += len(ix.Versions)
		}
	}
	out.Versions = make([]IndexVersion, 0, n)
	seen := make(map[string]struct{}, n)
	for _, ix := range []*Index{local, upstream} {
		if ix == nil {
			continue
		}
		if out.Name == "" {
			out.Name = ix.Name
		}
		for _, v := range ix.Versions {
			if _, dup := seen[v.Tag]; dup {
				continue
			}
			seen[v.Tag] = struct{}{}
			out.Versions = append(out.Versions, v)
		}
	}
	if err := out.normalize(); err != nil {
		return nil, err
	}
	return out, nil
}

// MarshalIndex renders an index exactly as a registry serves it.
func MarshalIndex(ix *Index) ([]byte, error) { return marshalJSON(ix) }
