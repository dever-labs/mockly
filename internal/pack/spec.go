package pack

import (
	"fmt"
	"strings"

	"github.com/dever-labs/mockly/internal/config"
)

// Spec is a parsed, validated packs: entry: a whole-pack reference plus its
// remap escape hatches.
type Spec struct {
	Ref        Reference
	PathPrefix string
	PortOffset int
	// HostImplicit says the ref was written without a registry host, so
	// Ref.Host is whatever the default was when it was parsed (see
	// MOCKLY_DEFAULT_REGISTRY_HOST) rather than something the user chose.
	HostImplicit bool
	// Allow is what the entry's allow: list grants the pack.
	Allow []Capability
}

// A Capability is something a pack can only do when its packs: entry allows
// it. A pack is third-party content: at request time its mocks produce their
// own responses and nothing else, unless the user opts in.
type Capability string

const (
	// CapWebhooks lets the pack's mocks fire their webhooks (outbound HTTP
	// calls, templated with request data). Without it they are removed.
	// Even with it they only reach public addresses; see CapLocalNetwork.
	CapWebhooks Capability = "webhooks"
	// CapLocalNetwork lets the pack's webhooks and SNMP traps also reach
	// this machine (including Mockly's own management API), loopback,
	// link-local and private-network addresses. Only meaningful together
	// with CapWebhooks or CapSNMPTraps.
	CapLocalNetwork Capability = "local-network"
	// CapGlobalFaults lets the pack's scenarios carry protocol-wide faults,
	// which affect every mock of that protocol — the local config's and
	// other packs' too — while the scenario is active. Without it the
	// faults are removed from the pack's scenarios.
	CapGlobalFaults Capability = "global-faults"
	// CapSNMPTraps lets the pack define SNMP traps, which are sent to the
	// address the pack names. Without it they are removed. Even with it they
	// only reach public addresses; see CapLocalNetwork.
	CapSNMPTraps Capability = "snmp-traps"
)

// Capabilities lists every capability, in the order they are documented.
var Capabilities = []Capability{CapWebhooks, CapLocalNetwork, CapGlobalFaults, CapSNMPTraps}

// Allows reports whether the entry grants c.
func (s Spec) Allows(c Capability) bool {
	for _, a := range s.Allow {
		if a == c {
			return true
		}
	}
	return false
}

// parseAllow validates an allow: list.
func parseAllow(list []string) ([]Capability, error) {
	var out []Capability
	seen := map[Capability]bool{}
	for _, v := range list {
		c := Capability(v)
		known := false
		for _, k := range Capabilities {
			known = known || k == c
		}
		if !known {
			names := make([]string, len(Capabilities))
			for i, k := range Capabilities {
				names[i] = string(k)
			}
			return nil, fmt.Errorf("allow: unknown capability %q (known: %s)", v, strings.Join(names, ", "))
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	if seen[CapLocalNetwork] && !seen[CapWebhooks] && !seen[CapSNMPTraps] {
		return nil, fmt.Errorf("allow: %q only widens what the pack's webhooks and SNMP traps may reach, so it needs %q or %q as well", CapLocalNetwork, CapWebhooks, CapSNMPTraps)
	}
	return out, nil
}

// ParseSpecs validates and parses a config's packs: list. Each ref must parse,
// must be a whole-pack reference (no inline #mock-id fragment), and must be
// unique by host/namespace/name. The returned specs preserve declaration order
// (which determines pack-vs-pack id/conflict precedence).
func ParseSpecs(specs []config.PackSpec) ([]Spec, error) {
	out := make([]Spec, 0, len(specs))
	seen := map[string]bool{}
	for i, s := range specs {
		ref, err := ParseReference(s.Ref)
		if err != nil {
			return nil, fmt.Errorf("packs[%d]: %w", i, err)
		}
		if ref.MockID != "" {
			return nil, fmt.Errorf("packs[%d]: ref %q must not include a #mock-id fragment", i, s.Ref)
		}
		key := ref.RepositoryRef()
		if seen[key] {
			return nil, fmt.Errorf("packs[%d]: duplicate pack %s", i, key)
		}
		seen[key] = true
		if s.PortOffset < 0 || s.PortOffset >= maxPort {
			return nil, fmt.Errorf("packs[%d] (%s): port_offset %d is out of range: it is added to every port the pack binds, so it must be between 0 and %d",
				i, key, s.PortOffset, maxPort-1)
		}
		if s.PathPrefix != "" {
			if err := config.CheckPathPrefix(s.PathPrefix); err != nil {
				return nil, fmt.Errorf("packs[%d] (%s): %w", i, key, err)
			}
		}
		allow, err := parseAllow(s.Allow)
		if err != nil {
			return nil, fmt.Errorf("packs[%d] (%s): %w", i, key, err)
		}
		out = append(out, Spec{Ref: ref, PathPrefix: s.PathPrefix, PortOffset: s.PortOffset, HostImplicit: !RefHasHost(s.Ref), Allow: allow})
	}
	return out, nil
}
