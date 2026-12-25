package pack

import (
	"fmt"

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
		out = append(out, Spec{Ref: ref, PathPrefix: s.PathPrefix, PortOffset: s.PortOffset, HostImplicit: !RefHasHost(s.Ref)})
	}
	return out, nil
}
