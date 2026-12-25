package pack

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/dever-labs/mockly/internal/config"
)

// PackConfig is one installed pack's loaded config (see LoadPackConfig),
// ready to merge, with the packs: entry that pulled it in.
type PackConfig struct {
	Spec   Spec
	Label  string // "host/namespace/name:resolved_tag", for messages
	Config *config.Config
}

// originLocal names the local config as the source of a mock or a setting.
const originLocal = "local config"

// MergePacks merges pack configs into local, in declaration order, and
// returns warnings for everything that was overridden or ignored on the way.
// Rules (#229):
//
//   - local always wins: a pack mock whose id the local config also defines
//     is replaced by the local one, which is served where the pack's mock
//     would have been — on the pack's own HTTP listener if it has one —
//     unless the local mock names a listener itself;
//   - between packs, the later-declared pack wins on an id collision;
//   - every such override is reported as a warning naming both sides;
//   - lists keyed by name instead of id (AMQP exchanges) follow the same
//     precedence; lists with neither (users, bindings, ...) are appended to,
//     minus exact duplicates;
//   - scenarios merge by id under the same precedence;
//   - a pack's port_offset/path_prefix are applied to its own config first;
//   - a protocol the local config doesn't declare is taken from the pack; one
//     it declares but disables stays disabled;
//   - a protocol both use must be on the same port — Mockly runs one server
//     per protocol — except HTTP, where a pack on another port gets its own
//     named listener. The server's settings come from whoever declared the
//     protocol first; a later pack that sets them differently gets a warning,
//     or an error where it can't work at all: TLS on one side only, or a
//     different GraphQL path (the GraphQL server has one endpoint);
//   - what is left after the id rules must not overlap: two mocks from
//     different sources that claim the same HTTP/WebSocket path, gRPC method
//     or GraphQL operation on the same port are a hard error, resolved with
//     path_prefix/port_offset or by overriding the mock by id. This is the
//     half of the conflict check that CheckConflicts can't do before the
//     packs are downloaded.
//
// Pack configs are modified in place. The result should be validated with
// config.Validate before use.
func MergePacks(local *config.Config, packs []PackConfig) ([]string, error) {
	if err := protocolShapeError(reflect.TypeOf(config.ProtocolsConfig{})); err != nil {
		return nil, err
	}
	m := &merger{
		local:     local,
		lp:        reflect.ValueOf(&local.Protocols).Elem(),
		packs:     packs,
		skip:      make([]map[string]bool, len(packs)),
		owner:     map[string]string{},
		httpOwner: map[int]string{},
		origins:   map[string]map[string]string{},
	}
	recordOrigins(m.origins, &local.Protocols, originLocal)

	for i := range packs {
		if err := m.prepare(i); err != nil {
			return nil, err
		}
	}
	m.relocateOverrides()
	if err := m.checkSurfaces(); err != nil {
		return nil, err
	}
	for i := range packs {
		m.mergePack(i)
	}
	m.mergeScenarios()
	return m.warnings, nil
}

// merger is the state of one MergePacks call.
type merger struct {
	local *config.Config
	lp    reflect.Value // local.Protocols
	packs []PackConfig
	// skip[i] lists the protocols of pack i that take no part in the merge:
	// ones the pack doesn't enable, and ones the local config disables.
	skip []map[string]bool
	// owner is who declared each protocol's server (absent: the local
	// config); httpOwner the same per HTTP port.
	owner     map[string]string
	httpOwner map[int]string
	// origins maps "<protocol>.<list field>" to the source of each id (or
	// name) merged so far.
	origins  map[string]map[string]string
	warnings []string
}

func (m *merger) warnf(format string, args ...any) {
	m.warnings = append(m.warnings, fmt.Sprintf(format, args...))
}

func (m *merger) ownerOf(proto string) string {
	if o := m.owner[proto]; o != "" {
		return o
	}
	return originLocal
}

func (m *merger) httpOwnerOf(port int) string {
	if o := m.httpOwner[port]; o != "" {
		return o
	}
	return originLocal
}

// prepare applies pack i's remaps and lines its protocols up with the
// servers the merged config will run: adopting a protocol the local config
// doesn't declare, checking that a shared server can serve the pack as it
// expects, and routing its HTTP mocks to listeners.
func (m *merger) prepare(i int) error {
	pc := m.packs[i]
	m.skip[i] = map[string]bool{}
	if err := applyRemaps(pc.Config, pc.Spec, pc.Label); err != nil {
		return err
	}
	pp := reflect.ValueOf(&pc.Config.Protocols).Elem()
	for f := 0; f < pp.NumField(); f++ {
		proto := yamlName(pp.Type().Field(f).Tag.Get("yaml"))
		pv, lv := pp.Field(f), m.lp.Field(f)
		if pv.IsNil() || !pv.Elem().FieldByName("Enabled").Bool() {
			m.skip[i][proto] = true
			continue
		}
		switch {
		case lv.IsNil():
			// Adopt the pack's protocol settings with empty lists; the
			// lists are then merged like any other.
			shell := reflect.New(pv.Elem().Type())
			shell.Elem().Set(pv.Elem())
			clearSlices(shell.Elem())
			lv.Set(shell)
			m.owner[proto] = pc.Label
			if proto == "http" {
				m.httpOwner[pc.Config.Protocols.HTTP.Port] = pc.Label
			}
		case !lv.Elem().FieldByName("Enabled").Bool():
			m.warnf("%s: the local config disables %s, so the pack's %s mocks are not served", pc.Label, proto, proto)
			m.skip[i][proto] = true
			continue
		default:
			if err := m.shareServer(proto, lv.Elem(), pv.Elem(), protocolDefaults(f), pc.Label); err != nil {
				return err
			}
		}
		if proto == "http" {
			if err := m.routeHTTP(pc); err != nil {
				return err
			}
		}
	}
	return nil
}

// protocolDefaults returns the config of protocol field f as the loader
// leaves it when nothing but the protocol's name is written.
func protocolDefaults(f int) reflect.Value {
	var cfg config.Config
	pv := reflect.ValueOf(&cfg.Protocols).Elem().Field(f)
	pv.Set(reflect.New(pv.Type().Elem()))
	config.ApplyDefaults(&cfg)
	return pv.Elem()
}

// shareServer checks that a pack can be served by the protocol server
// someone else already declared (lv), whose settings win. defaults tells a
// setting the pack chose from one it merely left alone.
func (m *merger) shareServer(proto string, lv, pv, defaults reflect.Value, label string) error {
	owner := m.ownerOf(proto)
	if proto != "http" {
		lport, pport := int(lv.FieldByName("Port").Int()), int(pv.FieldByName("Port").Int())
		if lport != pport {
			return fmt.Errorf("%s wants %s on port %d, but %s is already served on port %d; Mockly runs one %s server, so give the pack a port_offset that lines them up",
				label, proto, pport, proto, lport, proto)
		}
		if err := m.shareTLS(proto, lport, tlsOf(lv), tlsOf(pv), owner, label); err != nil {
			return err
		}
	}
	if proto == "graphql" {
		lpath, ppath := graphQLPath(lv.FieldByName("Path").String()), graphQLPath(pv.FieldByName("Path").String())
		if lpath != ppath {
			return graphQLPathError(label, ppath, "", owner, lpath, int(lv.FieldByName("Port").Int()))
		}
	}

	// Every other setting the pack sets differently is ignored: say so.
	var ignored []string
	t := pv.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		switch f.Name {
		case "Enabled", "Port", "TLS", "Path", "OpenAPI", "AsyncAPI":
			// Checked above, or (the spec files) already turned into mocks.
			continue
		}
		if f.Type.Kind() == reflect.Slice || reflect.DeepEqual(pv.Field(i).Interface(), defaults.Field(i).Interface()) {
			continue
		}
		if !reflect.DeepEqual(lv.Field(i).Interface(), pv.Field(i).Interface()) {
			ignored = append(ignored, yamlName(f.Tag.Get("yaml")))
		}
	}
	if len(ignored) > 0 {
		m.warnf("%s: its %s settings (%s) are ignored; the %s server is configured by %s",
			label, proto, strings.Join(ignored, ", "), proto, owner)
	}
	return nil
}

// shareTLS decides what happens when a pack lands on a server (or HTTP
// listener) that already exists. TLS on one side only can't work — the
// pack's clients, or everyone else's, could no longer connect — so that is
// an error. Two TLS setups that merely differ (another certificate) still
// serve the pack; the existing one stays, with a warning.
func (m *merger) shareTLS(proto string, port int, have, want *config.TLSConfig, owner, label string) error {
	on := func(t *config.TLSConfig) bool { return t != nil && t.Enabled }
	word := func(enabled bool) string {
		if enabled {
			return "with TLS"
		}
		return "without TLS"
	}
	switch {
	case on(have) != on(want):
		advice := "make the two agree"
		if proto == "http" {
			advice = "give the pack a port_offset so it gets its own listener, or make the two agree"
		}
		return fmt.Errorf("%s expects %s on port %d %s, but %s serves that port %s; %s",
			label, proto, port, word(on(want)), owner, word(on(have)), advice)
	case on(have) && !reflect.DeepEqual(have, want):
		m.warnf("%s: its TLS settings for %s on port %d are ignored; the port keeps the TLS settings of %s", label, proto, port, owner)
	}
	return nil
}

// tlsOf returns a protocol config's TLS block, if the protocol has one.
func tlsOf(v reflect.Value) *config.TLSConfig {
	f := v.FieldByName("TLS")
	if !f.IsValid() {
		return nil
	}
	t, _ := f.Interface().(*config.TLSConfig)
	return t
}

func graphQLPath(p string) string {
	if p == "" {
		return defaultGraphQLPath
	}
	return p
}

// routeHTTP routes the pack's mocks onto the local HTTP server: a pack port
// that matches the default port or an existing listener reuses it; any other
// port becomes a new named listener ("pack-<name>[-<listener>]").
func (m *merger) routeHTTP(pc PackConfig) error {
	lh, ph := m.local.Protocols.HTTP, pc.Config.Protocols.HTTP
	used := map[string]bool{}
	for _, l := range lh.Listeners {
		used[l.Name] = true
	}
	target := func(port int, tls *config.TLSConfig, name string) (string, error) {
		if lh.Port == port {
			return "", m.shareTLS("http", port, lh.TLS, tls, m.httpOwnerOf(port), pc.Label)
		}
		for _, l := range lh.Listeners {
			if l.Port == port {
				return l.Name, m.shareTLS("http", port, l.TLS, tls, m.httpOwnerOf(port), pc.Label)
			}
		}
		base := name
		for n := 2; used[name]; n++ {
			name = fmt.Sprintf("%s-%d", base, n)
		}
		used[name] = true
		lh.Listeners = append(lh.Listeners, config.HTTPListener{Name: name, Port: port, TLS: tls})
		m.httpOwner[port] = pc.Label
		return name, nil
	}
	base := "pack-" + pc.Spec.Ref.Name
	to, err := target(ph.Port, ph.TLS, base)
	if err != nil {
		return err
	}
	route := map[string]string{"": to}
	for _, l := range ph.Listeners {
		if route[l.Name], err = target(l.Port, l.TLS, base+"-"+l.Name); err != nil {
			return err
		}
	}
	// LoadPackConfig guarantees every listener a pack mock names is one the
	// pack declares, so every mock is rerouted.
	for i := range ph.Mocks {
		if to, ok := route[ph.Mocks[i].Listener]; ok {
			ph.Mocks[i].Listener = to
		}
	}
	return nil
}

// relocateOverrides makes a local HTTP mock that overrides a pack's mock
// replace it in place: it moves to the listener the pack's mock would have
// been served on, so the route doesn't silently disappear from the pack's
// port. A local mock that names a listener itself stays there.
func (m *merger) relocateOverrides() {
	lh := m.local.Protocols.HTTP
	if lh == nil {
		return
	}
	ports := httpListenerPorts(lh)
	// Only the local config's own mocks are in the list at this point.
	for li := range lh.Mocks {
		lm := &lh.Mocks[li]
		if lm.ID == "" || lm.Listener != "" {
			continue
		}
		// The pack whose mock would have been served: the last one.
		var to, from string
		for i, pc := range m.packs {
			if m.skip[i]["http"] {
				continue
			}
			for _, pm := range pc.Config.Protocols.HTTP.Mocks {
				if pm.ID == lm.ID {
					to, from = pm.Listener, pc.Label
				}
			}
		}
		if to != "" {
			lm.Listener = to
			m.warnf("http mock %q from %s takes the place of the one from %s and is served on its port %d (set listener: on the local mock to serve it elsewhere)",
				lm.ID, originLocal, from, ports[to])
		}
	}
}

// httpListenerPorts maps each listener name ("" is the default) to its port.
func httpListenerPorts(h *config.HTTPConfig) map[string]int {
	ports := map[string]int{"": h.Port}
	for _, l := range h.Listeners {
		ports[l.Name] = l.Port
	}
	return ports
}

// surfaceClaim is one mock's claim on a routing surface: a path, gRPC method
// or GraphQL operation on a port.
type surfaceClaim struct {
	proto, kind, surface string
	port                 int
	id                   string
}

// claims lists the surfaces the mocks of one source claim, for the protocols
// that route by path/method/operation. Ports and HTTP listeners are those of
// the merged config (merged), which every source has been lined up with.
func claims(p *config.ProtocolsConfig, merged *config.ProtocolsConfig, skip map[string]bool) []surfaceClaim {
	var out []surfaceClaim
	if h := p.HTTP; h != nil && h.Enabled && !skip["http"] {
		ports := httpListenerPorts(merged.HTTP)
		for _, mock := range h.Mocks {
			port, ok := ports[mock.Listener]
			if !ok {
				continue // an undeclared listener: config.Validate reports it
			}
			path := httpMockPath(mock)
			if path == "" {
				path = "*" // both match every path
			}
			out = append(out, surfaceClaim{"http", "path", path, port, mock.ID})
		}
	}
	if ws := p.WebSocket; ws != nil && ws.Enabled && !skip["websocket"] {
		for _, mock := range ws.Mocks {
			if mock.Path != "" {
				out = append(out, surfaceClaim{"websocket", "path", mock.Path, merged.WebSocket.Port, mock.ID})
			}
		}
	}
	if g := p.GRPC; g != nil && g.Enabled && !skip["grpc"] {
		for _, svc := range g.Services {
			for _, mock := range svc.Mocks {
				if mock.Method != "" {
					out = append(out, surfaceClaim{"grpc", "method", mock.Method, merged.GRPC.Port, mock.ID})
				}
			}
		}
	}
	if gq := p.GraphQL; gq != nil && gq.Enabled && !skip["graphql"] {
		for _, mock := range gq.Mocks {
			op := strings.TrimSpace(mock.OperationType + " " + mock.OperationName)
			if op == "" {
				op = "*" // any operation
			}
			out = append(out, surfaceClaim{"graphql", "operation", op, merged.GraphQL.Port, mock.ID})
		}
	}
	return out
}

// checkSurfaces is the id-aware half of the conflict check. Mocks that share
// an id are not in conflict — one replaces the other — so it looks only at
// the mocks that will be served, and fails if two of them claim the same
// surface on the same port without having a source in common.
//
// "A source in common" is what lets one source serve several mocks on a
// path (GET and POST /pay), and lets the local config override just one of
// them: the overriding mock stands in for the pack's, so it counts as that
// pack's too.
func (m *merger) checkSurfaces() error {
	type source struct {
		label  string
		claims []surfaceClaim
	}
	sources := []source{{originLocal, claims(&m.local.Protocols, &m.local.Protocols, nil)}}
	for i, pc := range m.packs {
		sources = append(sources, source{pc.Label, claims(&pc.Config.Protocols, &m.local.Protocols, m.skip[i])})
	}

	// Per protocol and id: every source that defines it, and the one whose
	// definition is served (the local config, else the last pack).
	type idKey struct{ proto, id string }
	definers := map[idKey][]string{}
	for _, s := range sources {
		for _, c := range s.claims {
			if k := (idKey{c.proto, c.id}); c.id != "" && !contains(definers[k], s.label) {
				definers[k] = append(definers[k], s.label)
			}
		}
	}
	winner := func(k idKey) string {
		d := definers[k]
		if d[0] == originLocal {
			return originLocal
		}
		return d[len(d)-1]
	}

	type served struct {
		claim   surfaceClaim
		source  string
		sources []string // source, plus every source whose mock this one replaces
	}
	type surfaceKey struct {
		proto, surface string
		port           int
	}
	taken := map[surfaceKey][]served{}
	for _, s := range sources {
		for _, c := range s.claims {
			mine := served{claim: c, source: s.label, sources: []string{s.label}}
			if c.id != "" {
				k := idKey{c.proto, c.id}
				if winner(k) != s.label {
					continue // replaced by another source's mock of the same id
				}
				mine.sources = definers[k]
			}
			key := surfaceKey{c.proto, c.surface, c.port}
			for _, other := range taken[key] {
				if !intersects(mine.sources, other.sources) {
					return fmt.Errorf("pack: %s conflict on port %d: %s %q is claimed by both %s and %s; remap the pack with path_prefix or port_offset, or give the two mocks the same id so that one replaces the other",
						c.proto, c.port, c.kind, c.surface, describeClaim(other.source, other.claim), describeClaim(mine.source, mine.claim))
				}
			}
			taken[key] = append(taken[key], mine)
		}
	}
	return nil
}

func describeClaim(source string, c surfaceClaim) string {
	if c.id == "" {
		return source
	}
	return fmt.Sprintf("%s (mock %q)", source, c.id)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func intersects(a, b []string) bool {
	for _, x := range a {
		if contains(b, x) {
			return true
		}
	}
	return false
}

// mergePack merges the lists of every protocol pack i takes part in.
func (m *merger) mergePack(i int) {
	pc := m.packs[i]
	pp := reflect.ValueOf(&pc.Config.Protocols).Elem()
	for f := 0; f < pp.NumField(); f++ {
		proto := yamlName(pp.Type().Field(f).Tag.Get("yaml"))
		if m.skip[i][proto] {
			continue
		}
		switch proto {
		case "http":
			// Listeners were merged by routeHTTP.
			m.mergeLists(m.lp.Field(f).Elem(), pp.Field(f).Elem(), proto, pc.Label, map[string]bool{"Listeners": true})
		case "grpc":
			m.mergeGRPC(m.local.Protocols.GRPC, pc.Config.Protocols.GRPC, pc.Label)
		default:
			m.mergeLists(m.lp.Field(f).Elem(), pp.Field(f).Elem(), proto, pc.Label, nil)
		}
	}
}

// overrides records that the mock (or named entry) id from winner replaces
// the one from loser.
func (m *merger) overrides(what, id, winner, loser string) {
	m.warnf("%s %q from %s overrides the one from %s", what, id, winner, loser)
}

// mergeGRPC merges gRPC services. Mock ids are unique across all services,
// so precedence is applied to mocks wherever they live.
func (m *merger) mergeGRPC(lg, pg *config.GRPCConfig, label string) {
	key := "grpc.Mocks"
	if m.origins[key] == nil {
		m.origins[key] = map[string]string{}
	}
	for _, svc := range pg.Services {
		kept := svc
		kept.Mocks = nil
		for _, mock := range svc.Mocks {
			switch owner := m.origins[key][mock.ID]; {
			case mock.ID == "":
			case owner == originLocal:
				m.overrides("grpc mock", mock.ID, originLocal, label)
				continue
			case owner != "":
				for si := range lg.Services {
					ms := lg.Services[si].Mocks[:0]
					for _, x := range lg.Services[si].Mocks {
						if x.ID != mock.ID {
							ms = append(ms, x)
						}
					}
					lg.Services[si].Mocks = ms
				}
				m.overrides("grpc mock", mock.ID, label, owner)
			}
			if mock.ID != "" {
				m.origins[key][mock.ID] = label
			}
			kept.Mocks = append(kept.Mocks, mock)
		}
		if len(kept.Mocks) > 0 || len(svc.Mocks) == 0 {
			lg.Services = append(lg.Services, kept)
		}
	}
}

// mergeLists merges every list of a protocol config (dst, src are the
// dereferenced structs):
//
//   - items with an ID field, or failing that a Name field (AMQP exchanges):
//     by that key — local wins, a later pack wins over an earlier one, each
//     with a warning;
//   - anything else (users, bindings, ...): appended unless an identical item
//     is already there.
func (m *merger) mergeLists(dst, src reflect.Value, proto, label string, skip map[string]bool) {
	t := src.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Type.Kind() != reflect.Slice || skip[f.Name] {
			continue
		}
		d, s := dst.Field(i), src.Field(i)
		keyField, what := listKey(f, proto)
		if keyField == "" {
			for j := 0; j < s.Len(); j++ {
				if !containsEqual(d, s.Index(j)) {
					d.Set(reflect.Append(d, s.Index(j)))
				}
			}
			continue
		}
		key := proto + "." + f.Name
		if m.origins[key] == nil {
			m.origins[key] = map[string]string{}
		}
		for j := 0; j < s.Len(); j++ {
			item := s.Index(j)
			id := item.FieldByName(keyField).String()
			switch owner := m.origins[key][id]; {
			case id == "":
				d.Set(reflect.Append(d, item))
			case owner == originLocal:
				m.overrides(what, id, originLocal, label)
			case owner != "":
				for k := 0; k < d.Len(); k++ {
					if d.Index(k).FieldByName(keyField).String() == id {
						d.Index(k).Set(item)
					}
				}
				m.overrides(what, id, label, owner)
				m.origins[key][id] = label
			default:
				d.Set(reflect.Append(d, item))
				m.origins[key][id] = label
			}
		}
	}
}

// listKey returns the field a protocol list's items are identified by — "ID",
// else "Name", else "" — and what to call one of them in a message.
func listKey(f reflect.StructField, proto string) (keyField, what string) {
	elem := f.Type.Elem()
	switch {
	case hasStringField(elem, "ID"):
		return "ID", proto + " mock"
	case hasStringField(elem, "Name"):
		return "Name", proto + " " + strings.ToLower(f.Name) + " entry"
	}
	return "", ""
}

// mergeScenarios merges every pack's scenarios by id: local wins, a later
// pack wins over an earlier one.
func (m *merger) mergeScenarios() {
	origin := map[string]string{}
	for _, s := range m.local.Scenarios {
		origin[s.ID] = originLocal
	}
	for _, pc := range m.packs {
		for _, s := range pc.Config.Scenarios {
			switch owner := origin[s.ID]; {
			case owner == originLocal:
				m.overrides("scenario", s.ID, originLocal, pc.Label)
			case owner != "":
				for i := range m.local.Scenarios {
					if m.local.Scenarios[i].ID == s.ID {
						m.local.Scenarios[i] = s
					}
				}
				m.overrides("scenario", s.ID, pc.Label, owner)
				origin[s.ID] = pc.Label
			default:
				m.local.Scenarios = append(m.local.Scenarios, s)
				origin[s.ID] = pc.Label
			}
		}
	}
}

// recordOrigins marks every mock id (and list entry name) already in p as
// owned by origin.
func recordOrigins(origins map[string]map[string]string, p *config.ProtocolsConfig, origin string) {
	v := reflect.ValueOf(p).Elem()
	for i := 0; i < v.NumField(); i++ {
		pv := v.Field(i)
		if pv.IsNil() {
			continue
		}
		proto := yamlName(v.Type().Field(i).Tag.Get("yaml"))
		s := pv.Elem()
		for j := 0; j < s.NumField(); j++ {
			f := s.Type().Field(j)
			if f.Type.Kind() != reflect.Slice {
				continue
			}
			keyField, _ := listKey(f, proto)
			if keyField == "" {
				continue
			}
			key := proto + "." + f.Name
			if origins[key] == nil {
				origins[key] = map[string]string{}
			}
			for k := 0; k < s.Field(j).Len(); k++ {
				if id := s.Field(j).Index(k).FieldByName(keyField).String(); id != "" {
					origins[key][id] = origin
				}
			}
		}
	}
	if p.GRPC != nil {
		if origins["grpc.Mocks"] == nil {
			origins["grpc.Mocks"] = map[string]string{}
		}
		for _, svc := range p.GRPC.Services {
			for _, m := range svc.Mocks {
				if m.ID != "" {
					origins["grpc.Mocks"][m.ID] = origin
				}
			}
		}
	}
}

// protocolShapeError checks that every protocol config (a field of protocols,
// which is config.ProtocolsConfig outside tests) has the shape the merge
// relies on, so that a protocol added later either merges correctly or fails
// loudly instead of panicking or silently losing a pack's content:
//
//   - a pointer to a struct with a yaml name, a bool Enabled and an int Port
//     (port_offset shifts Port; no other port field is known, bar FTP's);
//   - whose fields are scalars or pointers to structs (settings: taken from
//     whoever declares the protocol first, see shareServer) or slices of
//     structs (lists: merged by mergeLists).
//
// Anything else — a []string, a map, a second port — has no merge rule yet.
func protocolShapeError(protocols reflect.Type) error {
	var problems []string
	for i := 0; i < protocols.NumField(); i++ {
		pf := protocols.Field(i)
		name := "protocols." + yamlName(pf.Tag.Get("yaml"))
		if yamlName(pf.Tag.Get("yaml")) == "" || pf.Type.Kind() != reflect.Pointer || pf.Type.Elem().Kind() != reflect.Struct {
			problems = append(problems, fmt.Sprintf("%s (%s) must be a pointer to a struct with a yaml name", pf.Name, pf.Type))
			continue
		}
		t := pf.Type.Elem()
		if f, ok := t.FieldByName("Enabled"); !ok || f.Type.Kind() != reflect.Bool {
			problems = append(problems, name+" needs a bool Enabled field")
		}
		if f, ok := t.FieldByName("Port"); !ok || f.Type.Kind() != reflect.Int {
			problems = append(problems, name+" needs an int Port field")
		}
		for j := 0; j < t.NumField(); j++ {
			f := t.Field(j)
			field := fmt.Sprintf("%s: field %s (%s)", name, f.Name, f.Type)
			switch k := f.Type.Kind(); {
			case k == reflect.Bool || k == reflect.String || (k >= reflect.Int && k <= reflect.Float64):
				known := f.Name == "Port" || (pf.Name == "FTP" && f.Name == "PassivePortStart")
				if strings.Contains(f.Name, "Port") && !known {
					problems = append(problems, field+" looks like a port that port_offset doesn't shift")
				}
			case k == reflect.Pointer:
				if f.Type.Elem().Kind() != reflect.Struct {
					problems = append(problems, field+" is a pointer to something other than a struct")
				}
			case k == reflect.Slice:
				if f.Type.Elem().Kind() != reflect.Struct {
					problems = append(problems, field+" is a list of non-structs, which packs would silently lose")
				}
			default:
				problems = append(problems, field+" has a kind the merge has no rule for")
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("pack: the pack merge (internal/pack/merge.go) can't handle the protocol config as it is now defined; teach it the new shape:\n  - %s",
		strings.Join(problems, "\n  - "))
}

func hasStringField(t reflect.Type, name string) bool {
	f, ok := t.FieldByName(name)
	return ok && f.Type.Kind() == reflect.String
}

func clearSlices(v reflect.Value) {
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).Kind() == reflect.Slice {
			v.Field(i).Set(reflect.Zero(v.Field(i).Type()))
		}
	}
}

func containsEqual(list, item reflect.Value) bool {
	for i := 0; i < list.Len(); i++ {
		if reflect.DeepEqual(list.Index(i).Interface(), item.Interface()) {
			return true
		}
	}
	return false
}

// labelFor renders the human-facing name of an installed pack.
func labelFor(in Installed) string {
	return in.Entry.Ref + ":" + in.Entry.ResolvedTag
}

// LoadInstalled loads every installed pack's config (in order) for MergePacks.
func LoadInstalled(installed []Installed) ([]PackConfig, []string, error) {
	out := make([]PackConfig, 0, len(installed))
	var warnings []string
	for _, in := range installed {
		label := labelFor(in)
		cfg, w, err := LoadPackConfig(in.Pack, label)
		if err != nil {
			return nil, nil, err
		}
		warnings = append(warnings, w...)
		out = append(out, PackConfig{Spec: in.Spec, Label: label, Config: cfg})
	}
	return out, warnings, nil
}
