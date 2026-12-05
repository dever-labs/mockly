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
		if s.PortOffset < 0 {
			return nil, fmt.Errorf("packs[%d]: port_offset must not be negative", i)
		}
		prefix := strings.TrimRight(s.PathPrefix, "/")
		if s.PathPrefix != "" && !strings.HasPrefix(prefix, "/") {
			return nil, fmt.Errorf("packs[%d]: path_prefix %q must start with \"/\"", i, s.PathPrefix)
		}
		out = append(out, Spec{Ref: ref, PathPrefix: prefix, PortOffset: s.PortOffset})
	}
	return out, nil
}
