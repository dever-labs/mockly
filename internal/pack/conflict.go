package pack

import (
	"fmt"
	"strings"
)

// PackFootprint is one pack's footprint plus its optional remap, as declared in
// a mockly.yaml packs: entry, fed to the conflict pre-check in declaration
// order. Ref is used only for error messages.
type PackFootprint struct {
	Ref        string
	Footprint  Footprint
	PortOffset int    // added to every port this pack binds
	PathPrefix string // prepended to every literal path this pack serves
}

// claim records who owns a bound port and which surfaces (paths/services) are
// taken on it.
type claim struct {
	protocol string
	owner    string
	surfaces map[string]string // surface -> owning ref
}

// CheckConflicts verifies that the local footprint and each pack footprint
// (applied in declaration order, after remaps) can coexist in one merged Mockly
// process. Because packs merge into a single process:
//
//   - two endpoints on the same port but a DIFFERENT protocol is a hard bind
//     conflict (only one listener can bind a port);
//   - the same protocol on the same port is fine — they share one listener —
//     unless two mocks claim the same surface (path/service);
//   - different ports never conflict.
//
// It returns an error naming the first conflict (and the involved parties), or
// nil. port_offset/path_prefix remaps are the escape hatch to resolve a
// reported conflict without editing the packs themselves.
//
// Surface overlap is matched by exact string equality (paths, "re:"-prefixed
// regexes, and gRPC services alike). This is a conservative, best-effort check:
// it never false-positives, but it will not catch a semantic overlap between,
// say, a wildcard and a literal path — consistent with the pre-check being a
// fast safety net, not a guarantee.
func CheckConflicts(local Footprint, packs []PackFootprint) error {
	ports := map[int]*claim{}

	if err := claimFootprint(ports, "local config", local, 0, ""); err != nil {
		return err
	}
	for _, p := range packs {
		owner := p.Ref
		if owner == "" {
			owner = "pack"
		}
		if err := claimFootprint(ports, owner, p.Footprint, p.PortOffset, p.PathPrefix); err != nil {
			return err
		}
	}
	return nil
}

func claimFootprint(ports map[int]*claim, owner string, fp Footprint, portOffset int, pathPrefix string) error {
	for protocol, endpoints := range fp {
		for _, ep := range endpoints {
			port := ep.Port + portOffset
			existing, taken := ports[port]
			if taken && existing.protocol != protocol {
				return fmt.Errorf("pack: port %d conflict: %s wants it for %s, but %s already binds it for %s",
					port, owner, protocol, existing.owner, existing.protocol)
			}
			if !taken {
				existing = &claim{protocol: protocol, owner: owner, surfaces: map[string]string{}}
				ports[port] = existing
			}
			for _, s := range remappedSurfaces(ep, pathPrefix) {
				if prevOwner, dup := existing.surfaces[s]; dup {
					return fmt.Errorf("pack: %s conflict on port %d: %q claimed by both %s and %s",
						protocol, port, s, prevOwner, owner)
				}
				existing.surfaces[s] = owner
			}
		}
	}
	return nil
}

// remappedSurfaces returns an endpoint's surfaces (paths + services) with
// pathPrefix applied to literal paths. Regex paths ("re:" prefix) and services
// are left unprefixed — prefixing a regex is meaningless.
func remappedSurfaces(ep Endpoint, pathPrefix string) []string {
	var out []string
	for _, p := range ep.Paths {
		if pathPrefix != "" && !strings.HasPrefix(p, "re:") {
			p = pathPrefix + p
		}
		out = append(out, "path:"+p)
	}
	for _, s := range ep.Services {
		out = append(out, "svc:"+s)
	}
	return out
}
