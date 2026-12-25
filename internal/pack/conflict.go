package pack

import (
	"fmt"
	"sort"
)

// PackFootprint is one pack's footprint plus its optional remap, as declared in
// a mockly.yaml packs: entry, fed to the conflict pre-check in declaration
// order. Ref is used only for error messages.
type PackFootprint struct {
	Ref        string
	Footprint  Footprint
	PortOffset int    // added to every port this pack binds
	PathPrefix string // prepended to the paths this pack serves
}

// claim records who first claimed a port (or a single-server protocol), and
// for GraphQL the one path its endpoint is served at.
type claim struct {
	protocol string
	owner    string
	port     int
	path     string
}

// portAdvice says how to get a pack (label, currently remapped by offset)
// that wants a single-server protocol on port want onto the port that owner
// already serves it on. port_offset only moves ports up, and moves all of a
// pack's ports, so it is only suggested where it can work.
func portAdvice(proto, label string, offset, want int, owner string, have int) string {
	const all = "port_offset shifts every port a pack binds"
	if have > want {
		return fmt.Sprintf("set port_offset: %d on %s (%s)", offset+have-want, label, all)
	}
	if owner == originLocal {
		return fmt.Sprintf("port_offset cannot move a pack's ports down, so change protocols.%s.port in the local config to %d", proto, want)
	}
	return fmt.Sprintf("port_offset cannot move a pack's ports down, so raise the port_offset of %s by %d instead (%s)", owner, want-have, all)
}

// defaultGraphQLPath is where the GraphQL server listens when no path is set.
const defaultGraphQLPath = "/graphql"

// CheckConflicts is the pre-download half of the conflict check: it verifies,
// from the tiny manifest footprints alone, that the local config and each
// pack (applied in declaration order, after remaps) can bind their ports in
// one merged Mockly process:
//
//   - two endpoints on the same port but a DIFFERENT protocol is a hard bind
//     conflict (only one listener can bind a port);
//   - the same protocol on the same port is fine — they share one listener;
//   - one protocol can't be served on two different ports: Mockly runs a
//     single server per protocol. HTTP is the exception — extra ports become
//     named listeners;
//   - GraphQL is served at a single path, so every source must agree on it.
//     A path_prefix that would move one pack's GraphQL endpoint away from the
//     path another source uses is therefore an error, not a remap;
//   - a passive port range (Endpoint.PassivePorts: FTP data connections)
//     moves with port_offset and must still start at a valid port. Its ports
//     are NOT each claimed like a server port: the FTP server takes the
//     first free port of the range for a data connection and skips the ones
//     in use, so another server inside the range is not a bind conflict —
//     the default gRPC port (50051) lies inside the default FTP passive
//     range (50000-50999), and that configuration works.
//
// It returns an error naming the first conflict (and the involved parties), or
// nil. port_offset/path_prefix remaps are the escape hatch to resolve a
// reported conflict without editing the packs themselves.
//
// Whether two sources claim the same path/service on a shared port is NOT
// decided here: a footprint doesn't carry mock ids, and two mocks with the
// same id are an override (local wins, later pack wins), not a conflict.
// MergePacks makes that check on the loaded configs, where ids are known.
func CheckConflicts(local Footprint, packs []PackFootprint) error {
	ports := map[int]*claim{}
	protoPorts := map[string]*claim{} // single-server protocol -> who claimed it, on which port

	if err := claimFootprint(ports, protoPorts, originLocal, local, 0, ""); err != nil {
		return err
	}
	for _, p := range packs {
		owner := p.Ref
		if owner == "" {
			owner = "pack"
		}
		if err := claimFootprint(ports, protoPorts, owner, p.Footprint, p.PortOffset, p.PathPrefix); err != nil {
			return err
		}
	}
	return nil
}

func claimFootprint(ports map[int]*claim, protoPorts map[string]*claim, owner string, fp Footprint, portOffset int, pathPrefix string) error {
	for _, protocol := range sortedProtocols(fp) {
		for _, ep := range fp[protocol] {
			port := ep.Port + portOffset
			if port < 1 || port > maxPort {
				return fmt.Errorf("pack: port_offset %d moves %s's %s port %d to %d, which is not a valid port (1-%d); use a smaller offset",
					portOffset, owner, protocol, ep.Port, port, maxPort)
			}
			if r := ep.PassivePorts; r != nil {
				if from := r.From + portOffset; from < 1 || from > maxPort {
					return fmt.Errorf("pack: port_offset %d moves %s's %s passive port range, which starts at port %d, to %d, which is not a valid port (1-%d); use a smaller offset",
						portOffset, owner, protocol, r.From, from, maxPort)
				}
			}
			if existing, taken := ports[port]; taken && existing.protocol != protocol {
				return fmt.Errorf("pack: port %d conflict: %s wants it for %s, but %s already binds it for %s",
					port, owner, protocol, existing.owner, existing.protocol)
			} else if !taken {
				ports[port] = &claim{protocol: protocol, owner: owner, port: port}
			}
			if protocol == "http" {
				continue
			}
			mine := &claim{protocol: protocol, owner: owner, port: port}
			if protocol == "graphql" {
				mine.path = pathPrefix + graphQLEndpointPath(ep)
			}
			prev, ok := protoPorts[protocol]
			if !ok {
				protoPorts[protocol] = mine
				continue
			}
			if prev.port != port {
				return fmt.Errorf("pack: %s conflict: %s wants it on port %d, but %s serves it on port %d — Mockly runs one %s server, so the ports must be the same: %s",
					protocol, owner, port, prev.owner, prev.port, protocol, portAdvice(protocol, owner, portOffset, port, prev.owner, prev.port))
			}
			if prev.path != mine.path {
				return graphQLPathError(owner, mine.path, pathPrefix, prev.owner, prev.path, port)
			}
		}
	}
	return nil
}

// graphQLPathError reports two sources that want the one GraphQL endpoint at
// different paths.
func graphQLPathError(owner, path, pathPrefix, prevOwner, prevPath string, port int) error {
	if pathPrefix != "" {
		return fmt.Errorf("pack: graphql conflict: %s's GraphQL endpoint cannot be remapped to %q (path_prefix %q) while %s serves GraphQL at %q on port %d — Mockly serves a single GraphQL endpoint, so every source must use the same path",
			owner, path, pathPrefix, prevOwner, prevPath, port)
	}
	return fmt.Errorf("pack: graphql conflict: %s serves GraphQL at %q, but %s serves it at %q on port %d — Mockly serves a single GraphQL endpoint, so every source must use the same path",
		owner, path, prevOwner, prevPath, port)
}

// sortedProtocols returns fp's protocols in a stable order, so the first
// conflict reported is deterministic.
func sortedProtocols(fp Footprint) []string {
	out := make([]string, 0, len(fp))
	for p := range fp {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
