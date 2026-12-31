package mocklydriver

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

// DefaultRegistryHost is the registry mockly resolves a pack reference
// without a host against, unless MOCKLY_DEFAULT_REGISTRY_HOST says otherwise.
const DefaultRegistryHost = "mockly-packs.dever.dk"

// Pack capabilities, for [PackEntry].Allow (see "Capabilities: allow" in the
// packs guide).
const (
	// AllowWebhooks lets the pack's webhooks fire, to public addresses only.
	AllowWebhooks = "webhooks"
	// AllowSNMPTraps lets the pack send its SNMP traps, to public addresses only.
	AllowSNMPTraps = "snmp-traps"
	// AllowLocalNetwork lets allowed webhooks and SNMP traps also reach this
	// machine, loopback, link-local and private addresses. Only valid
	// together with AllowWebhooks or AllowSNMPTraps.
	AllowLocalNetwork = "local-network"
	// AllowGlobalFaults keeps protocol-wide faults in the pack's scenarios.
	AllowGlobalFaults = "global-faults"
)

var packCapabilities = []string{AllowWebhooks, AllowLocalNetwork, AllowGlobalFaults, AllowSNMPTraps}

// PackEntry is one packs: entry with its remaps and capabilities. A plain
// reference in [Options].Packs is a PackEntry with only Ref set.
type PackEntry struct {
	// Ref is the pack reference, "[host/]namespace/name[:tag]".
	Ref string
	// PortOffset is added to every port the pack binds (0–65534).
	PortOffset int
	// PathPrefix confines the paths the pack serves to this prefix, such as
	// "/orders" or "/api/v2".
	PathPrefix string
	// Allow lists the capabilities the pack is granted: AllowWebhooks,
	// AllowSNMPTraps, AllowLocalNetwork, AllowGlobalFaults.
	Allow []string
}

// Validate reports what mockly would refuse in the entry, with mockly's own
// rules (Create and Ensure call it).
func (p PackEntry) Validate() error {
	if strings.TrimSpace(p.Ref) == "" {
		return fmt.Errorf("pack entry: ref must not be empty")
	}
	if p.PortOffset < 0 || p.PortOffset > 65534 {
		return fmt.Errorf("pack %s: port_offset %d is out of range: it is added to every port the pack binds, so it must be between 0 and 65534", p.Ref, p.PortOffset)
	}
	if p.PathPrefix != "" {
		if err := checkPathPrefix(p.PathPrefix); err != nil {
			return fmt.Errorf("pack %s: %w", p.Ref, err)
		}
	}
	seen := map[string]bool{}
	for _, a := range p.Allow {
		known := false
		for _, c := range packCapabilities {
			known = known || a == c
		}
		if !known {
			return fmt.Errorf("pack %s: allow: unknown capability %q (known: %s)", p.Ref, a, strings.Join(packCapabilities, ", "))
		}
		seen[a] = true
	}
	if seen[AllowLocalNetwork] && !seen[AllowWebhooks] && !seen[AllowSNMPTraps] {
		return fmt.Errorf("pack %s: allow: %q only widens what the pack's webhooks and SNMP traps may reach, so it needs %q or %q as well", p.Ref, AllowLocalNetwork, AllowWebhooks, AllowSNMPTraps)
	}
	return nil
}

// checkPathPrefix mirrors mockly's path_prefix rule: one or more literal
// segments of letters, digits, "-", "_", "." and "~", no "." or ".."
// segment and no trailing "/".
func checkPathPrefix(prefix string) error {
	const rule = `it must be one or more literal path segments such as "/payments" or "/api/v2" (letters, digits, "-", "_", "." and "~" only)`
	if !strings.HasPrefix(prefix, "/") || strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("path_prefix %q: %s", prefix, rule)
	}
	for _, seg := range strings.Split(prefix[1:], "/") {
		if seg == "" || seg == "." || seg == ".." || !prefixSegmentRe.MatchString(seg) {
			return fmt.Errorf("path_prefix %q: %s", prefix, rule)
		}
	}
	return nil
}

var (
	prefixSegmentRe = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)
	packSegmentRe   = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*$`)
)

// yaml renders the entry as an item of a packs: list.
func (p PackEntry) yaml() string {
	var sb strings.Builder
	sb.WriteString("  - ref: " + yamlStr(p.Ref) + "\n")
	if p.PathPrefix != "" {
		sb.WriteString("    path_prefix: " + yamlStr(p.PathPrefix) + "\n")
	}
	if p.PortOffset != 0 {
		sb.WriteString(fmt.Sprintf("    port_offset: %d\n", p.PortOffset))
	}
	if len(p.Allow) > 0 {
		quoted := make([]string, len(p.Allow))
		for i, a := range p.Allow {
			quoted[i] = yamlStr(a)
		}
		sb.WriteString("    allow: [" + strings.Join(quoted, ", ") + "]\n")
	}
	return sb.String()
}

// PackID returns the "host/namespace/name" id of a pack reference — what
// [InPack] and the management API's ?pack= take — the way mockly reads the
// reference: a first segment is the registry host only if it contains a "."
// or ":" or is "localhost"; otherwise the host is MOCKLY_DEFAULT_REGISTRY_HOST,
// else [DefaultRegistryHost]. The tag is dropped:
//
//	PackID("acme/api:^1")                          // "mockly-packs.dever.dk/acme/api"
//	PackID("registry.example.com/acme/api:1.2.0") // "registry.example.com/acme/api"
func PackID(ref string) (string, error) {
	host := strings.TrimSpace(os.Getenv("MOCKLY_DEFAULT_REGISTRY_HOST"))
	if host == "" {
		host = DefaultRegistryHost
	}
	return PackIDWithDefaultHost(ref, host)
}

// PackIDWithDefaultHost is [PackID] with the registry host a reference
// without one resolves against given explicitly.
func PackIDWithDefaultHost(ref, defaultHost string) (string, error) {
	raw := strings.TrimSpace(ref)
	if i := strings.Index(raw, "#"); i >= 0 {
		raw = raw[:i]
	}
	segs := strings.Split(raw, "/")
	host := defaultHost
	if strings.ContainsAny(segs[0], ".:") || segs[0] == "localhost" {
		host, segs = segs[0], segs[1:]
	}
	if len(segs) != 2 {
		return "", fmt.Errorf("pack reference %q must be [host/]namespace/name[:tag]", ref)
	}
	namespace, name := segs[0], segs[1]
	if i := strings.LastIndex(name, ":"); i >= 0 {
		if i == len(name)-1 {
			return "", fmt.Errorf("pack reference %q has an empty tag", ref)
		}
		name = name[:i]
	}
	for _, seg := range []string{namespace, name} {
		if len(seg) > 128 || !packSegmentRe.MatchString(seg) {
			return "", fmt.Errorf("pack reference %q: invalid namespace or name %q", ref, seg)
		}
	}
	return host + "/" + namespace + "/" + name, nil
}
