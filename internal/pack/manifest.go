package pack

import (
	"reflect"
	"sort"

	"github.com/dever-labs/mockly/internal/config"
)

// SchemaVersion is the pack manifest/info schema version.
const SchemaVersion = 1

// Endpoint is one (port, surface) a pack binds within a protocol. Paths apply
// to path-routed protocols (HTTP/WebSocket/GraphQL); Services to gRPC. For
// port-only protocols both are empty.
type Endpoint struct {
	Port     int      `json:"port"`
	Paths    []string `json:"paths,omitempty"`
	Services []string `json:"services,omitempty"`
	// PassivePorts is the pool of ports the protocol's server opens
	// short-lived listeners in, besides Port: the FTP passive data-port range
	// (protocols.ftp.passive_port_start). port_offset moves it along with
	// Port. Nil when the server has no such pool.
	PassivePorts *PortRange `json:"passive_ports,omitempty"`
}

// PortRange is an inclusive range of ports.
type PortRange struct {
	From int `json:"from"`
	To   int `json:"to"`
}

// ftpPassiveRangeSize is how many ports the FTP server's passive range spans
// from passive_port_start (rangeSize in ftpserver's listenPassive).
const ftpPassiveRangeSize = 1000

// Footprint declares a pack's protocol/port/path surface, keyed by protocol
// name ("http", "grpc", ...). It is small by construction and is the input to
// the pre-download conflict check. JSON object keys are emitted sorted, so the
// serialized form is deterministic.
type Footprint map[string][]Endpoint

// Manifest is the tiny (~1KB) metadata fetched before the tarball on every run
// during the conflict pre-check: footprint + tarball digest only.
type Manifest struct {
	SchemaVersion    int       `json:"schema_version"`
	Name             string    `json:"name"` // "namespace/name"
	Tag              string    `json:"tag"`  // concrete resolved tag
	Entrypoint       string    `json:"entrypoint"`
	MocklyMinVersion string    `json:"mockly_min_version,omitempty"`
	Footprint        Footprint `json:"footprint"`
	// Tarball digest/size is a property of the built pack.tar.gz and is filled
	// by the registry (or the build step) over the final artifact, so the copy
	// bundled inside the tarball leaves it nil.
	Tarball *TarballInfo `json:"tarball,omitempty"`
}

// TarballInfo is the content digest and size of a built pack.tar.gz.
type TarballInfo struct {
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

// MockSummary is one mock's human-facing summary line for info.json / the UI.
type MockSummary struct {
	ID       string `json:"id"`
	Protocol string `json:"protocol"`
	// Surface is a protocol-appropriate locator: "GET /api/x" for HTTP,
	// a gRPC method, a GraphQL operation, a WS path, etc.
	Surface string `json:"surface,omitempty"`
}

// Info is the richer, on-demand metadata (pack info/show and the Registry UI).
// Unlike Manifest it has no tight size budget and is never fetched during the
// ordinary conflict pre-check.
type Info struct {
	SchemaVersion int           `json:"schema_version"`
	Name          string        `json:"name"`
	Tag           string        `json:"tag"`
	Description   string        `json:"description,omitempty"`
	License       string        `json:"license,omitempty"`
	Owner         string        `json:"owner,omitempty"`
	Tags          []string      `json:"tags,omitempty"`
	Mocks         []MockSummary `json:"mocks,omitempty"`
}

// ComputeFootprint derives a pack's protocol/port/path footprint from its
// resolved config. Only protocols that are declared and enabled (i.e. that
// will actually bind a port at runtime) are included. Path/service detail is
// best-effort for HTTP/WebSocket/gRPC/GraphQL; every other protocol contributes
// a port-only endpoint, read generically so new protocols are covered without
// changes here. FTP's endpoint also carries its passive port range.
//
// Published packs are immutable and carry the footprint computed when they
// were built, and every consumer checks it against the pack's config (see
// checkFootprint). Changing the paths/services detail here is free. Making
// this report a port — or a GraphQL path — it did not report before, for a
// config that could already be packed, makes every such published pack
// understate its footprint and be refused: gate a change like that on the
// version of Mockly that built the pack.
func ComputeFootprint(cfg *config.Config) Footprint {
	if cfg == nil {
		return Footprint{}
	}
	fp := protocolsFootprint(&cfg.Protocols)
	// A merged config also binds the servers its packs run on their own.
	for i := range cfg.PackServers {
		for protocol, eps := range protocolsFootprint(&cfg.PackServers[i].Protocols) {
			fp[protocol] = append(fp[protocol], eps...)
		}
	}
	return fp
}

// protocolsFootprint is the footprint of one set of protocol blocks.
func protocolsFootprint(p *config.ProtocolsConfig) Footprint {
	fp := Footprint{}

	// HTTP: one endpoint per bound port (default + named listeners), each
	// carrying the paths of the mocks routed to it.
	if h := p.HTTP; h != nil && h.Enabled {
		portPaths := map[int][]string{h.Port: nil}
		listenerPort := map[string]int{}
		for _, l := range h.Listeners {
			listenerPort[l.Name] = l.Port
			portPaths[l.Port] = nil
		}
		for _, m := range h.Mocks {
			port := h.Port
			if m.Listener != "" {
				if lp, ok := listenerPort[m.Listener]; ok {
					port = lp
				}
			}
			portPaths[port] = append(portPaths[port], httpMockPath(m))
		}
		fp["http"] = endpointsFromPortPaths(portPaths)
	}

	if ws := p.WebSocket; ws != nil && ws.Enabled {
		paths := make([]string, 0, len(ws.Mocks))
		for _, m := range ws.Mocks {
			if m.Path != "" {
				paths = append(paths, m.Path)
			}
		}
		fp["websocket"] = []Endpoint{{Port: ws.Port, Paths: dedupeSorted(paths)}}
	}

	if g := p.GRPC; g != nil && g.Enabled {
		services := []string{}
		for _, svc := range g.Services {
			for _, m := range svc.Mocks {
				if m.Method != "" {
					services = append(services, m.Method)
				}
			}
		}
		fp["grpc"] = []Endpoint{{Port: g.Port, Services: dedupeSorted(services)}}
	}

	if gq := p.GraphQL; gq != nil && gq.Enabled {
		path := gq.Path
		if path == "" {
			path = "/graphql"
		}
		fp["graphql"] = []Endpoint{{Port: gq.Port, Paths: []string{path}}}
	}

	// Everything else: a generic port-only endpoint per declared+enabled
	// protocol, discovered reflectively over ProtocolsConfig.
	handled := map[string]bool{"http": true, "websocket": true, "grpc": true, "graphql": true}
	for name, port := range portOnlyProtocols(p, handled) {
		fp[name] = []Endpoint{{Port: port}}
	}
	// FTP also listens, per data connection, on a port of its passive range.
	if f := p.FTP; f != nil && f.Enabled && f.PassivePortStart > 0 {
		fp["ftp"][0].PassivePorts = &PortRange{From: f.PassivePortStart, To: min(f.PassivePortStart+ftpPassiveRangeSize-1, maxPort)}
	}
	return fp
}

// httpMockPath returns the routing surface of an HTTP mock: its regex path if
// set (regexes are only ever compared exactly during the pre-check), otherwise
// its literal path.
func httpMockPath(m config.HTTPMock) string {
	if m.Request.PathRegex != "" {
		return "re:" + m.Request.PathRegex
	}
	return m.Request.Path
}

func endpointsFromPortPaths(portPaths map[int][]string) []Endpoint {
	ports := make([]int, 0, len(portPaths))
	for port := range portPaths {
		ports = append(ports, port)
	}
	sort.Ints(ports)
	eps := make([]Endpoint, 0, len(ports))
	for _, port := range ports {
		eps = append(eps, Endpoint{Port: port, Paths: dedupeSorted(portPaths[port])})
	}
	return eps
}

// portOnlyProtocols reflectively reads every *XConfig pointer field of
// ProtocolsConfig that is non-nil, enabled, and not in skip, returning its
// yaml name -> port. This keeps the generic footprint path working for any
// protocol that exposes the common Enabled/Port fields without enumerating all
// of them here.
func portOnlyProtocols(p *config.ProtocolsConfig, skip map[string]bool) map[string]int {
	out := map[string]int{}
	v := reflect.ValueOf(p).Elem()
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		name := yamlName(t.Field(i).Tag.Get("yaml"))
		if name == "" || skip[name] {
			continue
		}
		fv := v.Field(i)
		if fv.Kind() != reflect.Pointer || fv.IsNil() {
			continue
		}
		elem := fv.Elem()
		enabled := elem.FieldByName("Enabled")
		port := elem.FieldByName("Port")
		if !enabled.IsValid() || !port.IsValid() || enabled.Kind() != reflect.Bool || !enabled.Bool() {
			continue
		}
		out[name] = int(port.Int())
	}
	return out
}

// yamlName extracts the field name from a yaml struct tag ("http,omitempty" ->
// "http").
func yamlName(tag string) string {
	for i := 0; i < len(tag); i++ {
		if tag[i] == ',' {
			return tag[:i]
		}
	}
	return tag
}

// dedupeSorted returns a sorted, de-duplicated copy of in with empties removed;
// nil when nothing remains (so JSON omits the field).
func dedupeSorted(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}
