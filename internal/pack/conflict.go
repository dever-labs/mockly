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

// claim records who first claimed a port, for which protocol, and for
// GraphQL the path its endpoint is served at.
type claim struct {
	protocol string
	owner    string
	port     int
	path     string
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
//   - the same protocol on the same port means sharing one server, which
//     only HTTP, WebSocket, gRPC, GraphQL and CoAP support (their mocks are
//     then checked for overlaps by MergePacks). For every other protocol a
//     server serves one source only, so that is an error here already;
//   - a shared GraphQL server has one endpoint path, so every source on the
//     port must agree on it. A path_prefix that would move one pack's
//     GraphQL endpoint away from the path the others use is therefore an
//     error, not a remap;
//   - the same protocol on another port is fine: an extra HTTP listener, or
//     for any other protocol a server of the pack's own.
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
	if err := claimFootprint(ports, originLocal, local, 0, ""); err != nil {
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
			mine := &claim{protocol: protocol, owner: owner, port: port}
			if protocol == "graphql" {
				mine.path = pathPrefix + graphQLEndpointPath(ep)
			}
			prev, taken := ports[port]
			switch {
			case !taken:
				ports[port] = mine
			case prev.protocol != protocol:
				return fmt.Errorf("pack: port %d conflict: %s wants it for %s, but %s already binds it for %s",
					port, owner, protocol, prev.owner, prev.protocol)
			case prev.owner == owner:
			case !sharedProtocols[protocol]:
				return exclusiveError(protocol, port, prev.owner, owner)
			case prev.path != mine.path:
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
		return fmt.Errorf("pack: graphql conflict: %s's GraphQL endpoint cannot be remapped to %q (path_prefix %q) while %s serves GraphQL at %q on port %d — a GraphQL server has a single endpoint, so every source on the port must use the same path (or give the pack a port_offset: it then runs a GraphQL server of its own)",
			owner, path, pathPrefix, prevOwner, prevPath, port)
	}
	return fmt.Errorf("pack: graphql conflict: %s serves GraphQL at %q, but %s serves it at %q on port %d — a GraphQL server has a single endpoint, so every source on the port must use the same path (or give the pack a port_offset: it then runs a GraphQL server of its own)",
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
