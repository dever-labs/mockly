package pack

import (
	"fmt"
	"sort"

	"github.com/Masterminds/semver/v3"
)

// verTag pairs a parsed semver version with the exact tag string it came from.
type verTag struct {
	v   *semver.Version
	tag string
}

// ResolveTag picks the concrete published tag a reference resolves to, given
// the list of tags currently available for the pack (as returned by a
// registry's index.json). Resolution is client-side:
//
//   - no tag / "latest" → the highest published version
//   - exact "2.3.0"     → that version, if published
//   - "^2.3.0"/"~2.3.0" → the highest published version satisfying the range
//
// Entries in available that are not pack versions (see semverRe: no build
// metadata, bounded numbers) are ignored. The returned tag is the exact
// string from available, suitable for writing to mockly.lock as resolved_tag.
func ResolveTag(ref Reference, available []string) (string, error) {
	parsed := make([]verTag, 0, len(available))
	for _, tag := range available {
		// isSemver, not just "parses": the library also reads "1.0", "v1.0.0"
		// and "1.0.0+build" as 1.0.0, and a pack version has one spelling
		// (see semverRe). With it, no two tags here compare as equal.
		if !isSemver(tag) {
			continue
		}
		v, err := semver.NewVersion(tag)
		if err != nil {
			continue
		}
		parsed = append(parsed, verTag{v, tag})
	}
	if len(parsed) == 0 {
		return "", fmt.Errorf("pack: %s has no published semver versions", ref.Repository())
	}
	// Highest first.
	sort.Slice(parsed, func(i, j int) bool { return parsed[i].v.GreaterThan(parsed[j].v) })

	switch {
	case ref.IsLatest():
		return highestMatch(parsed, func(*semver.Version) bool { return true }), nil

	case ref.IsExact():
		want, err := semver.NewVersion(ref.Tag)
		if err != nil {
			return "", fmt.Errorf("pack: invalid exact tag %q: %w", ref.Tag, err)
		}
		for _, p := range parsed {
			if p.v.Equal(want) {
				return p.tag, nil
			}
		}
		return "", fmt.Errorf("pack: %s has no published version %s", ref.Repository(), ref.Tag)

	default: // range
		constraint, err := semver.NewConstraint(ref.Tag)
		if err != nil {
			return "", fmt.Errorf("pack: invalid range %q: %w", ref.Tag, err)
		}
		if tag := highestMatch(parsed, constraint.Check); tag != "" {
			return tag, nil
		}
		return "", fmt.Errorf("pack: %s has no published version matching %q", ref.Repository(), ref.Tag)
	}
}

// highestMatch returns the tag of the highest version passing match. A stable
// version always wins over a prerelease one, even if the prerelease sorts
// higher, so pinning-free refs never silently resolve to a prerelease when a
// stable release exists. parsed must be sorted highest-first. Returns "" if
// nothing matches.
func highestMatch(parsed []verTag, match func(*semver.Version) bool) string {
	var prerelease string
	for _, p := range parsed {
		if !match(p.v) {
			continue
		}
		if p.v.Prerelease() == "" {
			return p.tag // highest stable match
		}
		if prerelease == "" {
			prerelease = p.tag // remember the highest prerelease match
		}
	}
	return prerelease
}
