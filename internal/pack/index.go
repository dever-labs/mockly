package pack

import (
	"slices"
	"sort"
	"strings"
	"time"
)

// IndexFileName is the per-pack version list served at
// /v1/packs/{namespace}/{name}/index.json.
const IndexFileName = "index.json"

// Index lists every published version of one pack. Like every other served
// artifact it is host-agnostic (no absolute URLs or registry hostnames), so a
// mirror can re-serve it byte-for-byte under a different host.
//
// The yank, removal and deprecation fields were added without a new
// schema_version: they are all omitted when unset (an index without them is
// byte-for-byte what it always was), and clients that predate them ignore
// unknown keys — so such a client still resolves a yanked version (see
// docs/packs/using-packs.md).
type Index struct {
	SchemaVersion int    `json:"schema_version"`
	Name          string `json:"name"`             // "namespace/name"
	Latest        string `json:"latest,omitempty"` // highest stable version that isn't yanked, else highest such prerelease
	// Deprecated, when set, says the whole pack should no longer be used.
	Deprecated *Deprecation   `json:"deprecated,omitempty"`
	Versions   []IndexVersion `json:"versions"`
}

// Deprecation is a pack's deprecation notice.
type Deprecation struct {
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

// IndexVersion is one published, immutable version of a pack.
type IndexVersion struct {
	Tag         string    `json:"tag"`
	PublishedAt time.Time `json:"published_at"`
	// SHA256 is the pack.tar.gz digest (hex), letting a reader cross-check a
	// version's manifest without a second round-trip.
	SHA256 string `json:"sha256"`
	// Yanked versions are skipped by "latest" and by ranges; an exact pin
	// (or a lock entry) still gets one, with a warning.
	Yanked       bool   `json:"yanked,omitempty"`
	YankedReason string `json:"yanked_reason,omitempty"`
	// Removed versions (always yanked too) had their files deleted by the
	// registry operator. The entry stays, as a tombstone: the tag can never
	// be published again, and its files answer 410.
	Removed bool `json:"removed,omitempty"`
}

// Available returns the tags ranges and "latest" may resolve to: every
// version that isn't yanked (or removed), in index order.
func (ix *Index) Available() []string {
	out := make([]string, 0, len(ix.Versions))
	for _, v := range ix.Versions {
		if !v.Yanked && !v.Removed {
			out = append(out, v.Tag)
		}
	}
	return out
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
	available := ix.Available()
	if !slices.ContainsFunc(available, isSemver) {
		ix.Latest = "" // every version is yanked
		return nil
	}
	latest, err := ResolveTag(Reference{Tag: LatestTag}, available)
	if err != nil {
		return err
	}
	ix.Latest = latest
	return nil
}

// MergeIndex combines a registry's own index with an upstream one (a
// pull-through mirror). Versions stored locally win on a tag collision; the
// rest come from upstream. Either side may be nil. The result is sorted and
// its "latest" resolved once, at the end, so merging costs O(n log n) in the
// number of versions (an upstream pack with thousands of versions is merged
// in milliseconds, not seconds).
//
// The result never lists more versions than a client accepts in an index
// (maxIndexVersions): clients refuse a longer one, which would make the
// whole pack unusable through the mirror. Over the limit, upstream-only
// versions are left out first, so every version stored here (everything
// ever pulled through) stays listed; dropped reports how many were left
// out. Within a side, prereleases go before stable versions, each oldest
// first (by publish time, then tag), and the highest stable version of the
// whole merge is never left out: "latest", and a range over stable
// versions (which never matches a prerelease), resolve against the result
// as they would against the full list — unless the stable versions alone
// are over the limit, when the oldest of those go too. Only if the local
// versions alone were over the limit — which a registry's own index can't
// be — would local versions go as well.
// A version left out is still served: pulling an exact tag through the
// mirror asks the upstream's own index, and a lockfile pins exact tags.
func MergeIndex(local, upstream *Index) (merged *Index, dropped int, err error) {
	out := &Index{SchemaVersion: SchemaVersion}
	var own, theirs []IndexVersion
	seen := make(map[string]struct{})
	// The upstream is the authority on its own pack's yanks, removals and
	// deprecation: a version mirrored here carries the upstream's flags.
	var flags map[string]IndexVersion
	if upstream != nil {
		out.Deprecated = upstream.Deprecated
		flags = make(map[string]IndexVersion, len(upstream.Versions))
		for _, v := range upstream.Versions {
			flags[v.Tag] = v
		}
	} else if local != nil {
		out.Deprecated = local.Deprecated
	}
	for side, ix := range []*Index{local, upstream} {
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
			if up, ok := flags[v.Tag]; ok && side == 0 {
				v.Yanked, v.YankedReason, v.Removed = up.Yanked, up.YankedReason, up.Removed
			}
			if side == 0 {
				own = append(own, v)
			} else {
				theirs = append(theirs, v)
			}
		}
	}
	if excess := len(own) + len(theirs) - maxIndexVersions; excess > 0 {
		keep := highestStable(own, theirs)
		theirs, dropped = dropForCap(theirs, excess, keep)
		if excess -= dropped; excess > 0 {
			var n int
			own, n = dropForCap(own, excess, keep)
			dropped += n
		}
	}
	out.Versions = make([]IndexVersion, 0, len(own)+len(theirs))
	out.Versions = append(append(out.Versions, own...), theirs...)
	if err := out.normalize(); err != nil {
		return nil, 0, err
	}
	return out, dropped, nil
}

// dropForCap returns vs without up to n of its versions, and how many it
// dropped: prereleases (and tags that aren't semver, which nothing resolves
// to) before stable versions, each oldest first (by publish time, then
// tag), and never the tag keep. vs is reordered.
func dropForCap(vs []IndexVersion, n int, keep string) ([]IndexVersion, int) {
	sort.SliceStable(vs, func(i, j int) bool {
		a, b := vs[i], vs[j]
		if a.Tag == keep || b.Tag == keep {
			return b.Tag == keep && a.Tag != keep // keep sorts last: dropped never
		}
		if sa, sb := isStableTag(a.Tag), isStableTag(b.Tag); sa != sb {
			return sb
		}
		if !a.PublishedAt.Equal(b.PublishedAt) {
			return a.PublishedAt.Before(b.PublishedAt)
		}
		return a.Tag < b.Tag
	})
	droppable := len(vs)
	if droppable > 0 && vs[droppable-1].Tag == keep {
		droppable--
	}
	n = min(n, droppable)
	return vs[n:], n
}

// isStableTag reports whether tag is a semver version without a prerelease.
func isStableTag(tag string) bool {
	return isSemver(tag) && !strings.Contains(tag, "-")
}

// highestStable returns the highest stable version among the given sides,
// or "" if there is none.
func highestStable(sides ...[]IndexVersion) string {
	var tags []string
	for _, vs := range sides {
		for _, v := range vs {
			if isStableTag(v.Tag) {
				tags = append(tags, v.Tag)
			}
		}
	}
	if len(tags) == 0 {
		return ""
	}
	latest, err := ResolveTag(Reference{Tag: LatestTag}, tags)
	if err != nil {
		return ""
	}
	return latest
}

// MarshalIndex renders an index exactly as a registry serves it.
func MarshalIndex(ix *Index) ([]byte, error) { return marshalJSON(ix) }
