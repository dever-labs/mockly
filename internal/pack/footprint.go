package pack

import (
	"fmt"
	"slices"
)

// bindings is the part of one protocol's footprint that the conflict
// pre-check (CheckConflicts) decides on, normalised: the ports it binds, the
// path of the GraphQL endpoint on each, and its passive port ranges. The
// rest of a footprint (HTTP/WebSocket paths, gRPC services) is description.
type bindings struct {
	ports        []int          // sorted, without duplicates
	graphQLPaths map[int]string // graphql only: port -> endpoint path
	passive      []PortRange
}

func bindingsOf(protocol string, endpoints []Endpoint) bindings {
	b := bindings{}
	if protocol == "graphql" {
		b.graphQLPaths = map[int]string{}
	}
	for _, ep := range endpoints {
		if protocol == "graphql" {
			// The first endpoint of a port counts, as in CheckConflicts.
			if _, seen := b.graphQLPaths[ep.Port]; !seen {
				b.graphQLPaths[ep.Port] = graphQLEndpointPath(ep)
			}
		}
		b.ports = append(b.ports, ep.Port)
		if ep.PassivePorts != nil {
			b.passive = append(b.passive, *ep.PassivePorts)
		}
	}
	slices.Sort(b.ports)
	b.ports = slices.Compact(b.ports)
	return b
}

// graphQLEndpointPath is the path a footprint's GraphQL endpoint is served
// at: its first path, or the server's default when it names none.
func graphQLEndpointPath(ep Endpoint) string {
	if len(ep.Paths) > 0 && ep.Paths[0] != "" {
		return ep.Paths[0]
	}
	return defaultGraphQLPath
}

// covers reports whether one of ranges contains all of r.
func covers(ranges []PortRange, r PortRange) bool {
	return slices.ContainsFunc(ranges, func(have PortRange) bool { return have.From <= r.From && r.To <= have.To })
}

// compareFootprints compares the footprint a manifest declares with the one
// its config has, on what the conflict pre-check goes by and nothing else:
//
//   - per protocol, the SET of ports (order and duplicates don't matter);
//   - the GraphQL endpoint path of each port (none declared means the
//     default, "/graphql");
//   - per protocol, the passive port ranges (FTP).
//
// The paths and services an endpoint lists are descriptive — MergePacks
// checks surfaces on the loaded configs, where mock ids are known — so a
// difference there is ignored: how they are derived may change between
// versions of Mockly, and a published pack can't be rebuilt.
//
// missing lists what the config binds and the manifest does not declare (a
// GraphQL endpoint declared at another path included): the pre-check did not
// see it. extra lists what the manifest declares and the config does not
// bind: the pre-check was only stricter than it had to be.
func compareFootprints(declared, actual Footprint) (missing, extra []string) {
	diff := func(have, want Footprint, wrongPath bool) (out []string) {
		for _, protocol := range sortedProtocols(want) {
			h, w := bindingsOf(protocol, have[protocol]), bindingsOf(protocol, want[protocol])
			for _, port := range w.ports {
				switch {
				case !slices.Contains(h.ports, port):
					out = append(out, fmt.Sprintf("%s on port %d", protocol, port))
				case wrongPath && h.graphQLPaths[port] != w.graphQLPaths[port]:
					out = append(out, fmt.Sprintf("%s on port %d at %s (declared at %s)", protocol, port, w.graphQLPaths[port], h.graphQLPaths[port]))
				}
			}
			for _, r := range w.passive {
				if !covers(h.passive, r) {
					out = append(out, fmt.Sprintf("%s passive ports %d-%d", protocol, r.From, r.To))
				}
			}
		}
		return out
	}
	return diff(declared, actual, true), diff(actual, declared, false)
}
