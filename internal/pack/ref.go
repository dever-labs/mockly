// Package pack implements the mock-pack format: versioned, distributable
// bundles of Mockly YAML plus metadata, addressed by Docker/OCI-style
// references (host/namespace/name:tag). See issue #229.
package pack

import (
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// DefaultRegistryHost is the hardcoded public registry used for references
// that omit a host segment, Docker-style. It can be overridden for a single
// process via the MOCKLY_DEFAULT_REGISTRY_HOST environment variable (applied
// only to host-less references; an explicit host in a reference always wins).
const DefaultRegistryHost = "mockly-packs.dever.dk"

// defaultHostEnv overrides DefaultRegistryHost for host-less references.
const defaultHostEnv = "MOCKLY_DEFAULT_REGISTRY_HOST"

// LatestTag is the implicit tag for a reference written without one, meaning
// "the newest published version" at install/update time.
const LatestTag = "latest"

// Reference is a parsed pack reference, e.g.
//
//	mockly-registry.acme.internal/payments-team/payments-api:^2.3.0
//	payments-team/payments-api            (host defaulted, latest)
//	mockly-packs.dever.dk/acme/legacy:1.0.2#get-order   (inline single-mock)
//
// The wire protocol underneath is Mockly's own index+tarball API; only the
// naming convention is borrowed from Docker/OCI.
type Reference struct {
	Host      string // resolved registry host (never empty after Parse)
	Namespace string
	Name      string
	// Tag as written: "" or "latest" mean newest; "2.3.0" is exact; "^2.3.0"
	// and "~2.3.0" are client-resolved semver ranges.
	Tag string
	// MockID is the optional "#fragment" of an inline single-mock `from:`
	// reference; empty for whole-pack references.
	MockID string
}

// Length caps of the reference grammar. Each part ends up as a path segment
// on a registry's disk and in the local build store, where a name longer
// than the filesystem allows would otherwise surface as an I/O error
// (ENAMETOOLONG) instead of an invalid reference. 128 is Docker's limit for
// a tag, and far more than a readable name or version needs.
const (
	maxSegmentLen = 128 // a namespace or a name
	maxTagLen     = 128 // a tag as written, including a ^ or ~ range prefix
)

// cappedRegexp is a regexp that additionally refuses strings longer than max
// bytes. Every use of the grammar gets the length cap by construction.
type cappedRegexp struct {
	re  *regexp.Regexp
	max int
}

func (c cappedRegexp) MatchString(s string) bool {
	return len(s) <= c.max && c.re.MatchString(s)
}

var (
	// segmentRe validates a namespace or name segment: lowercase alphanumeric
	// runs separated by single ., _ or - (the Docker repository grammar), at
	// most maxSegmentLen long.
	segmentRe = cappedRegexp{regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*$`), maxSegmentLen}
	// hostnameRe validates a registry hostname: dot-separated labels of
	// letters, digits and inner hyphens (the Docker domain grammar).
	hostnameRe = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?)*$`)
	// semverRe is the grammar of a pack version: semver.org 2.0.0
	// MAJOR.MINOR.PATCH with an optional -prerelease, at most maxTagLen
	// long, with two restrictions.
	//
	// No build metadata ("+build"). Semver says two versions differing only
	// in build metadata have the same precedence, so "1.0.0" and
	// "1.0.0+aaa" would be two tags — two directories on a registry, two
	// different tarballs — that every range and "latest" has to treat as one
	// version, and which of them a client got would be an accident of
	// ordering. A pack version is its tag: one spelling per version.
	//
	// Bounded numbers. MAJOR, MINOR and PATCH have at most 9 digits and a
	// numeric prerelease identifier at most 18, so every number fits an
	// int64 (and the first three an int32) in any implementation; semver
	// itself puts no bound on them, and "99999999999999999999.0.0" compares
	// differently depending on who parses it. As in semver, numbers have no
	// leading zeros.
	semverRe = cappedRegexp{regexp.MustCompile(`^(0|[1-9]\d{0,8})\.(0|[1-9]\d{0,8})\.(0|[1-9]\d{0,8})` +
		`(?:-((?:0|[1-9]\d{0,17}|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d{0,17}|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?$`), maxTagLen}
)

// truncateForError shortens an over-long (rejected) part of a reference so
// an error message quoting it stays readable.
func truncateForError(s string) string {
	const keep = 64
	if len(s) <= keep {
		return s
	}
	return fmt.Sprintf("%s… (%d characters)", s[:keep], len(s))
}

// defaultHost returns the host used for references with no host segment.
func defaultHost() string {
	if h := strings.TrimSpace(os.Getenv(defaultHostEnv)); h != "" {
		return h
	}
	return DefaultRegistryHost
}

// isHostSegment applies Docker's exact rule: the first slash-separated segment
// is a registry host only if it contains a '.' or ':' (port), or is literally
// "localhost". Otherwise the whole reference is namespace/name against the
// default host.
func isHostSegment(seg string) bool {
	return strings.ContainsAny(seg, ".:") || seg == "localhost"
}

// validateHost checks a registry host is hostname[:port] (or a bracketed IPv6
// literal with an optional port) and nothing else. The host flows verbatim
// into registry URLs and local store paths, so "..", path separators,
// userinfo and the like must never get this far.
func validateHost(host string) error {
	name, port, hasPort := host, "", false
	if strings.HasPrefix(host, "[") {
		end := strings.Index(host, "]")
		if end < 0 {
			return fmt.Errorf("pack: invalid registry host %q", host)
		}
		name = host[1:end]
		if net.ParseIP(name) == nil || !strings.Contains(name, ":") {
			return fmt.Errorf("pack: invalid registry host %q", host)
		}
		if rest := host[end+1:]; rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return fmt.Errorf("pack: invalid registry host %q", host)
			}
			port, hasPort = rest[1:], true
		}
	} else {
		if i := strings.LastIndex(host, ":"); i >= 0 {
			name, port, hasPort = host[:i], host[i+1:], true
		}
		if len(name) > 253 || !hostnameRe.MatchString(name) {
			return fmt.Errorf("pack: invalid registry host %q", host)
		}
		// A top-level domain is never all digits (RFC 3696 §2), so a name
		// ending in a numeric label is an IPv4 address or nothing:
		// "127.0.0.1.5077" or "localhost.5000" is a port written with a dot.
		if last := name[strings.LastIndex(name, ".")+1:]; strings.Trim(last, "0123456789") == "" {
			if ip := net.ParseIP(name); ip == nil || ip.To4() == nil || strings.Contains(name, ":") {
				return fmt.Errorf("pack: invalid registry host %q (a hostname can't end in a numeric label; a port follows a \":\")", host)
			}
		}
	}
	if hasPort {
		if port == "" || len(port) > 5 || strings.Trim(port, "0123456789") != "" {
			return fmt.Errorf("pack: invalid port in registry host %q", host)
		}
		if n, _ := strconv.Atoi(port); n < 1 || n > 65535 {
			return fmt.Errorf("pack: invalid port in registry host %q", host)
		}
	}
	return nil
}

// isSemver reports whether s is a valid pack version (see semverRe): what a
// published tag, a lock's resolved_tag and the base of a range must be.
func isSemver(s string) bool { return semverRe.MatchString(s) }

var tenDigitsRe = regexp.MustCompile(`\d{10}`)

// tagProblem says what is wrong with a version that isSemver refuses, or ""
// when it is not recognisably an attempt at one (then the caller's generic
// message applies).
func tagProblem(version string) string {
	core, pre, hasPre := strings.Cut(version, "-")
	switch {
	case strings.Contains(version, "+"):
		return "build metadata (\"+...\") is not allowed in a pack version: versions differing only in build metadata would be the same version"
	case tenDigitsRe.MatchString(core):
		return "a version number may have at most 9 digits"
	case len(version) > 1 && (version[0] == 'v' || version[0] == 'V') && version[1] >= '0' && version[1] <= '9':
		return fmt.Sprintf("a version has no %q prefix (%s)", version[:1], version)
	}
	nums := strings.Split(core, ".")
	for _, n := range nums {
		if n == "" || strings.Trim(n, "0123456789") != "" {
			return "" // not MAJOR.MINOR.PATCH at all
		}
	}
	if len(nums) != 3 {
		return fmt.Sprintf("a version is three numbers, MAJOR.MINOR.PATCH (%s)", version)
	}
	for _, n := range nums {
		if len(n) > 1 && n[0] == '0' {
			return fmt.Sprintf("leading zeros are not allowed in a version (%s)", version)
		}
	}
	if !hasPre {
		return ""
	}
	for _, id := range strings.Split(pre, ".") {
		switch {
		case id == "":
			return fmt.Sprintf("a prerelease is dot-separated identifiers, none of them empty (%s)", version)
		case strings.Trim(id, "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz-") != "":
			return fmt.Sprintf("a prerelease may contain only letters, digits, \"-\" and \".\" (%s)", version)
		case strings.Trim(id, "0123456789") != "":
			// alphanumeric: any length, any leading digits
		case len(id) > 1 && id[0] == '0':
			return fmt.Sprintf("leading zeros are not allowed in a version (%s)", version)
		case len(id) > 18:
			return fmt.Sprintf("a numeric prerelease identifier may have at most 18 digits (%s)", version)
		}
	}
	return ""
}

// ParseReference parses a Docker/OCI-style pack reference. A missing host is
// filled from defaultHost(); a missing tag is left empty (meaning latest).
func ParseReference(s string) (Reference, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return Reference{}, fmt.Errorf("pack: empty reference")
	}

	// Split off an optional "#mock-id" inline fragment first.
	var mockID string
	if i := strings.Index(raw, "#"); i >= 0 {
		mockID = raw[i+1:]
		raw = raw[:i]
		if mockID == "" {
			return Reference{}, fmt.Errorf("pack: reference %q has empty #mock-id fragment", s)
		}
	}

	segs := strings.Split(raw, "/")

	var host string
	if isHostSegment(segs[0]) {
		host = segs[0]
		segs = segs[1:]
		if err := validateHost(host); err != nil {
			return Reference{}, fmt.Errorf("%w in reference %q (expected hostname[:port])", err, s)
		}
	} else {
		host = defaultHost()
		if err := validateHost(host); err != nil {
			return Reference{}, fmt.Errorf("%w from %s (expected hostname[:port])", err, defaultHostEnv)
		}
	}

	// What remains must be exactly namespace/name. Mockly does not use deeper
	// repository paths (unlike arbitrary Docker nesting).
	if len(segs) != 2 {
		return Reference{}, fmt.Errorf("pack: reference %q must be [host/]namespace/name[:tag], got %d path segments after host", s, len(segs))
	}
	namespace := segs[0]

	// The tag (if any) rides on the final segment: name[:tag].
	name, tag := segs[1], ""
	if i := strings.LastIndex(name, ":"); i >= 0 {
		name, tag = name[:i], name[i+1:]
		if tag == "" {
			return Reference{}, fmt.Errorf("pack: reference %q has empty tag", s)
		}
	}

	for what, seg := range map[string]string{"namespace": namespace, "name": name} {
		if len(seg) > maxSegmentLen {
			return Reference{}, fmt.Errorf("pack: %s %q is %d characters long, over the limit of %d", what, truncateForError(seg), len(seg), maxSegmentLen)
		}
	}
	if !segmentRe.MatchString(namespace) {
		return Reference{}, fmt.Errorf("pack: invalid namespace %q in reference %q", namespace, s)
	}
	if !segmentRe.MatchString(name) {
		return Reference{}, fmt.Errorf("pack: invalid name %q in reference %q", name, s)
	}

	ref := Reference{Host: host, Namespace: namespace, Name: name, Tag: tag, MockID: mockID}
	if err := validateTag(tag, s); err != nil {
		return Reference{}, err
	}
	return ref, nil
}

// RefHasHost reports whether a reference string names its registry host
// itself, as opposed to leaving it to the default.
func RefHasHost(s string) bool {
	return isHostSegment(strings.Split(strings.TrimSpace(s), "/")[0])
}

// validateTag checks an as-written tag: empty/latest are fine; a ^/~ prefix
// marks a range whose remainder must be semver; anything else must be an exact
// semver version. Range resolution against a registry index happens later.
func validateTag(tag, orig string) error {
	if len(tag) > maxTagLen {
		return fmt.Errorf("pack: tag %q is %d characters long, over the limit of %d", truncateForError(tag), len(tag), maxTagLen)
	}
	switch {
	case tag == "" || tag == LatestTag:
		return nil
	case strings.HasPrefix(tag, "^"), strings.HasPrefix(tag, "~"):
		if base := tag[1:]; !isSemver(base) {
			if why := tagProblem(base); why != "" {
				return fmt.Errorf("pack: invalid range tag %q in reference %q: %s", tag, orig, why)
			}
			return fmt.Errorf("pack: invalid range tag %q in reference %q (expected %c<major.minor.patch>)", tag, orig, tag[0])
		}
		return nil
	default:
		if !isSemver(tag) {
			if why := tagProblem(tag); why != "" {
				return fmt.Errorf("pack: invalid tag %q in reference %q: %s", tag, orig, why)
			}
			return fmt.Errorf("pack: invalid tag %q in reference %q (expected exact semver, ^range or ~range)", tag, orig)
		}
		return nil
	}
}

// IsRange reports whether the tag is a client-resolved semver range (^ or ~).
func (r Reference) IsRange() bool {
	return strings.HasPrefix(r.Tag, "^") || strings.HasPrefix(r.Tag, "~")
}

// IsLatest reports whether the reference resolves to the newest published
// version (no tag, or an explicit :latest).
func (r Reference) IsLatest() bool {
	return r.Tag == "" || r.Tag == LatestTag
}

// IsExact reports whether the tag pins one concrete semver version.
func (r Reference) IsExact() bool {
	return !r.IsLatest() && !r.IsRange()
}

// Repository returns the host-less "namespace/name" identity.
func (r Reference) Repository() string {
	return r.Namespace + "/" + r.Name
}

// RepositoryRef returns the host-qualified, tag-less "host/namespace/name"
// identity — the stable key a mockly.lock entry records (tag and resolved_tag
// are stored separately).
func (r Reference) RepositoryRef() string {
	return r.Host + "/" + r.Namespace + "/" + r.Name
}

// String renders the canonical "host/namespace/name[:tag][#mock-id]" form.
func (r Reference) String() string {
	var b strings.Builder
	b.WriteString(r.Host)
	b.WriteByte('/')
	b.WriteString(r.Namespace)
	b.WriteByte('/')
	b.WriteString(r.Name)
	if r.Tag != "" {
		b.WriteByte(':')
		b.WriteString(r.Tag)
	}
	if r.MockID != "" {
		b.WriteByte('#')
		b.WriteString(r.MockID)
	}
	return b.String()
}

// NewReference builds a Reference from already-split parts (e.g. URL path
// segments on the registry server), validating them with the same grammar
// ParseReference applies. A namespace, name or tag that could smuggle a path
// separator, "..", a fragment or a range never passes.
func NewReference(host, namespace, name, tag string) (Reference, error) {
	orig := host + "/" + namespace + "/" + name + ":" + tag
	// An empty host is a registry server naming a pack in its own storage.
	if host != "" {
		if err := validateHost(host); err != nil {
			return Reference{}, err
		}
	}
	if !segmentRe.MatchString(namespace) {
		return Reference{}, fmt.Errorf("pack: invalid namespace %q", namespace)
	}
	if !segmentRe.MatchString(name) {
		return Reference{}, fmt.Errorf("pack: invalid name %q", name)
	}
	if err := validateTag(tag, orig); err != nil {
		return Reference{}, err
	}
	return Reference{Host: host, Namespace: namespace, Name: name, Tag: tag}, nil
}
