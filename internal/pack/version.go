package pack

import (
	"fmt"
	"regexp"
	"runtime/debug"
	"strings"

	"github.com/Masterminds/semver/v3"
)

// MocklyVersion is the version of the running mockly, used to enforce a
// pack's mockly_min_version. Leave it empty to use the version the Go
// toolchain stamped into the binary (the module version: the git tag for a
// release built from a clean checkout of that tag, or the version given to
// `go install ...@vX.Y.Z`). A build can also set it explicitly:
//
//	go build -ldflags "-X github.com/dever-labs/mockly/internal/pack.MocklyVersion=1.4.0"
//
// When neither yields a release version — a development build: "(devel)", a
// pseudo-version between tags, a dirty checkout, a binary built without VCS
// information — the minimum version is not enforced: such a build can't say
// what it is, and refusing every pack that states a minimum would make
// development builds unusable.
var MocklyVersion string

// pseudoVersionRe matches the tail of a Go pseudo-version
// (v1.2.4-0.20260102150405-abcdef123456), i.e. an untagged commit.
var pseudoVersionRe = regexp.MustCompile(`(^|[.-])\d{14}-[0-9a-f]{12}$`)

// BuildVersion is the version this binary says it is, for `mockly --version`:
// MocklyVersion when set, else the version the Go toolchain stamped into it
// (v0.18.0 for a release; a pseudo-version, possibly "+dirty", between tags),
// else "(devel)". A version is always written with its "v" (MocklyVersion
// may be set as 1.4.0 or v1.4.0). Unlike runningVersion it does not judge
// whether that is a release.
func BuildVersion() string {
	v := strings.TrimSpace(MocklyVersion)
	if v == "" {
		if bi, ok := debug.ReadBuildInfo(); ok {
			v = bi.Main.Version
		}
	}
	switch {
	case v == "" || v == "(devel)":
		return "(devel)"
	case v[0] >= '0' && v[0] <= '9':
		return "v" + v
	}
	return v
}

// runningVersion returns the release version of this binary, or false if it
// is a development build (see MocklyVersion).
func runningVersion() (*semver.Version, bool) {
	raw := BuildVersion()
	if raw == "(devel)" || strings.Contains(raw, "+dirty") {
		return nil, false
	}
	v, err := semver.StrictNewVersion(strings.TrimPrefix(raw, "v"))
	if err != nil || pseudoVersionRe.MatchString(v.Prerelease()) {
		return nil, false
	}
	return v, true
}

// CheckMinVersion refuses a pack whose manifest requires a newer mockly than
// the one running (mockly_min_version). label names the pack in the error.
// A manifest without a minimum always passes; so does everything on a
// development build, whose version is unknown (see MocklyVersion). A
// minimum that is not a version is an error wherever the check is enforced.
func CheckMinVersion(m *Manifest, label string) error {
	if m == nil || m.MocklyMinVersion == "" {
		return nil
	}
	running, ok := runningVersion()
	if !ok {
		return nil
	}
	minimum, err := semver.NewVersion(m.MocklyMinVersion)
	if err != nil {
		return fmt.Errorf("pack: %s declares mockly_min_version %q, which is not a version", label, truncateForError(m.MocklyMinVersion))
	}
	if running.LessThan(minimum) {
		return fmt.Errorf("pack: %s requires mockly %s or newer, but this is mockly %s — upgrade mockly to use this pack",
			label, minimum.Original(), running.Original())
	}
	return nil
}
