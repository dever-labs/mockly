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

// MergeResult is what MergePacks reports besides the merged config.
type MergeResult struct {
	// Warnings names everything that was overridden or ignored: one line per
	// overridden mock, ignored setting or skipped protocol.
	Warnings []string
	// Packs summarises what each pack contributed, in declaration order.
	Packs []PackSummary
}

// PackSummary is one pack's share of a merged config.
type PackSummary struct {
	Label string // "host/namespace/name:resolved_tag"
	Spec  Spec
	// Mocks counts the pack's mocks that are served, by protocol. Mocks
	// overridden by the local config or a later pack are not in it.
	Mocks map[string]int
	// Overridden counts the pack's mocks that are not served because the
	// local config or a later pack defines the same id.
	Overridden int
}

// String renders the summary as one line: the pack, its resolved version,
// its served mocks by protocol and its remaps.
func (s PackSummary) String() string {
	protos := make([]string, 0, len(s.Mocks))
	for proto, n := range s.Mocks {
		if n > 0 {
			protos = append(protos, proto)
		}
	}
	sort.Strings(protos)
	parts := make([]string, len(protos))
	total := 0
	for i, proto := range protos {
		parts[i] = fmt.Sprintf("%d %s", s.Mocks[proto], proto)
		total += s.Mocks[proto]
	}
	out := s.Label + ": "
	switch {
	case total == 0:
		out += "no mocks served"
	case total == 1:
		out += parts[0] + " mock"
	default:
		out += strings.Join(parts, ", ") + " mocks"
	}
	if s.Overridden > 0 {
		out += fmt.Sprintf(", %d overridden", s.Overridden)
	}
	var remaps []string
	if s.Spec.PathPrefix != "" {
		remaps = append(remaps, "path_prefix "+s.Spec.PathPrefix)
	}
	if s.Spec.PortOffset != 0 {
		remaps = append(remaps, fmt.Sprintf("port_offset %d", s.Spec.PortOffset))
	}
	if len(remaps) > 0 {
		out += " (" + strings.Join(remaps, ", ") + ")"
	}
	return out
}

// MergePacks merges pack configs into local, in declaration order, and
// reports what was overridden or ignored on the way, plus a summary per
// pack. Rules (#229):
//
//   - a pack never changes the local config's mocks: no local mock is moved
//     to another port or path, or altered in any way, by a merge;
//   - ids decide which definition of a mock is served. Per protocol, an id
//     that several sources define is served once — the local config's
//     definition if it has one, else the last-declared pack's — exactly as
//     and where that source defined it. Every other definition is dropped,
//     with one warning each, which also says so when the dropped mock would
//     have answered somewhere the winning one does not (see checkSurfaces
//     for what an override does and does not excuse);
//   - what is served must not overlap between sources: see checkSurfaces;
//   - lists keyed by name instead of id (AMQP exchanges) follow the same
//     precedence; lists with neither (users, bindings, ...) are appended to,
//     minus exact duplicates;
//   - scenarios merge by id under the same precedence;
//   - a pack's port_offset/path_prefix are applied to its own config first
//     (see applyRemaps);
//   - a protocol the local config doesn't declare is taken from the pack; one
//     it declares but disables stays disabled;
//   - a protocol both use must be on the same port — Mockly runs one server
//     per protocol — except HTTP, where a pack on another port gets its own
//     named listener. The server's settings come from whoever declared the
//     protocol first; a later pack that sets them differently gets a warning,
//     or an error where it can't work at all: TLS on one side only, or a
//     different GraphQL path (the GraphQL server has one endpoint).
//
// Pack configs are modified in place. The result should be validated with
// config.Validate before use.
func MergePacks(local *config.Config, packs []PackConfig) (*MergeResult, error) {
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
		summary:   map[string]*PackSummary{},
	}
	recordOrigins(m.origins, &local.Protocols, originLocal)

	res := &MergeResult{}
	for i := range packs {
		m.summary[packs[i].Label] = &PackSummary{Label: packs[i].Label, Spec: packs[i].Spec, Mocks: map[string]int{}}
		if err := m.prepare(i); err != nil {
			return nil, err
		}
	}
	if err := m.checkSurfaces(); err != nil {
		return nil, err
	}
	for i := range packs {
		m.mergePack(i)
	}
	m.mergeScenarios()
	res.Warnings = m.warnings
	for i := range packs {
		res.Packs = append(res.Packs, *m.summary[packs[i].Label])
	}
	return res, nil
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
	// summary counts each pack's served and overridden mocks, by label.
	summary map[string]*PackSummary
}

// count records that label gained (+1) or lost (-1) a served mock of proto.
func (m *merger) count(label, proto string, delta int) {
	s := m.summary[label]
	if s == nil {
		return
	}
	s.Mocks[proto] += delta
	if delta < 0 {
		s.Overridden++
	}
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
			if err := m.shareServer(proto, lv.Elem(), pv.Elem(), protocolDefaults(f), pc.Label, pc.Spec.PortOffset); err != nil {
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
func (m *merger) shareServer(proto string, lv, pv, defaults reflect.Value, label string, offset int) error {
	owner := m.ownerOf(proto)
	if proto != "http" {
		lport, pport := int(lv.FieldByName("Port").Int()), int(pv.FieldByName("Port").Int())
		if lport != pport {
			return fmt.Errorf("%s wants %s on port %d, but %s serves it on port %d; Mockly runs one %s server, so the ports must be the same: %s",
				label, proto, pport, owner, lport, proto, portAdvice(proto, label, offset, pport, owner, lport))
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

// httpListenerPorts maps each listener name ("" is the default) to its port.
func httpListenerPorts(h *config.HTTPConfig) map[string]int {
	ports := map[string]int{"": h.Port}
	for _, l := range h.Listeners {
		ports[l.Name] = l.Port
	}
	return ports
}

// checkSurfaces is the id-aware half of the conflict check (CheckConflicts,
// before anything is downloaded, only sees ports). It is the one place the
// rule for what may be served together is decided:
//
//  1. Ids first. Per protocol, of all the mocks that share an id only the
//     winner is served: the local config's, else the last-declared pack's.
//     The others are dropped and take no further part.
//  2. Then, on every port, no two served mocks from different sources may
//     be able to answer the same request — whatever their ids and methods.
//     For HTTP, WebSocket and CoAP that means their paths overlap: equal
//     literals, a literal that a pattern matches ("/users/42" and
//     "/users/{id}"), two patterns some path fits, or anything within reach
//     of a regex or match-all. A pack's path_prefix confines all of its
//     paths to that prefix, so prefixed packs only meet where the prefixes
//     are equal or nested ("/pay" and "/pay/v2") and the paths under them
//     overlap. For gRPC it is the same method (or "*"), for GraphQL an
//     operation both would match.
//
// So an override excuses exactly one thing: the overriding mock and the
// mock(s) it replaces may claim the same surface, because the replaced ones
// are not served. It does not make the two sources one: every other mock of
// the pack whose mock was overridden is still checked against every local
// mock, the overriding one included, like any pair from different sources.
// Mocks from the same source are never checked against each other — a
// source may serve GET and POST on one path, or a catch-all behind its own
// specific mocks.
//
// The check runs on the remapped configs, before the lists are merged, so a
// conflict leaves the local config untouched.
func (m *merger) checkSurfaces() error {
	type source struct {
		label  string
		claims []surfaceClaim
	}
	sources := []source{{originLocal, claims(&m.local.Protocols, &m.local.Protocols, nil)}}
	for i, pc := range m.packs {
		sources = append(sources, source{pc.Label, claims(&pc.Config.Protocols, &m.local.Protocols, m.skip[i])})
	}

	// Per protocol and id, the source whose definition is served: the first
	// one if that is the local config, else the last.
	type idKey struct{ proto, id string }
	winner := map[idKey]string{}
	for _, s := range sources {
		for _, c := range s.claims {
			if k := (idKey{c.proto, c.id}); c.id != "" && winner[k] != originLocal {
				winner[k] = s.label
			}
		}
	}

	type served struct {
		claim  surfaceClaim
		source string
	}
	type portKey struct {
		proto string
		port  int
	}
	taken := map[portKey][]served{}
	for _, s := range sources {
		for _, c := range s.claims {
			if c.id != "" && winner[idKey{c.proto, c.id}] != s.label {
				continue // dropped: another source's mock of this id is served
			}
			key := portKey{c.proto, c.port}
			for _, other := range taken[key] {
				if other.source == s.label {
					continue
				}
				if hit, example := other.claim.overlap(c); hit {
					return conflictError(other.claim, c, other.source, s.label, example)
				}
			}
			taken[key] = append(taken[key], served{c, s.label})
		}
	}
	return nil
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
// the one from loser: one warning line per override. won and lost say where
// the two would answer (see place; "" for protocols without a routing
// surface). When they differ, dropping the loser leaves its route
// unanswered — the winner stays exactly where its source defined it — and
// the warning says where that is, so the user can add a mock there.
func (m *merger) overrides(what, id, winner, loser, won, lost string) {
	if lost == "" || won == lost {
		m.warnf("%s %q from %s overrides the one from %s", what, id, winner, loser)
		return
	}
	m.warnf("%s %q from %s overrides the one from %s, and stays where %s defines it (%s): %s is no longer answered by this id, so add a mock for it if you still need one there",
		what, id, winner, loser, winner, won, lost)
}

// place describes where a mock answers, for the override warning: its
// method/path and port for HTTP, its path, method or operation for the other
// routed protocols, "" for anything else. ports maps HTTP listener names to
// ports in the merged config.
func place(proto string, item reflect.Value, ports map[string]int) string {
	switch mock := item.Interface().(type) {
	case config.HTTPMock:
		method := mock.Request.Method
		if method == "" {
			method = "*"
		}
		return fmt.Sprintf("%s %s on port %d", method, mock.Request.DisplayPath(), ports[mock.Listener])
	case config.WebSocketMock:
		return "path " + mock.Path
	case config.CoAPMock:
		return mock.Method + " " + mock.DisplayPath()
	case config.GRPCMock:
		return "method " + mock.Method
	case config.GraphQLMock:
		if op := strings.TrimSpace(mock.OperationType + " " + mock.OperationName); op != "" {
			return "operation " + op
		}
		return "every operation"
	}
	return ""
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
			lost := place("grpc", reflect.ValueOf(mock), nil)
			switch owner := m.origins[key][mock.ID]; {
			case mock.ID == "":
			case owner == originLocal:
				m.overrides("grpc mock", mock.ID, originLocal, label, m.grpcPlace(lg, mock.ID), lost)
				m.summary[label].Overridden++
				continue
			case owner != "":
				was := m.grpcPlace(lg, mock.ID)
				for si := range lg.Services {
					ms := lg.Services[si].Mocks[:0]
					for _, x := range lg.Services[si].Mocks {
						if x.ID != mock.ID {
							ms = append(ms, x)
						}
					}
					lg.Services[si].Mocks = ms
				}
				m.overrides("grpc mock", mock.ID, label, owner, lost, was)
				m.count(owner, "grpc", -1)
			}
			if mock.ID != "" {
				m.origins[key][mock.ID] = label
			}
			m.count(label, "grpc", 1)
			kept.Mocks = append(kept.Mocks, mock)
		}
		if len(kept.Mocks) > 0 || len(svc.Mocks) == 0 {
			lg.Services = append(lg.Services, kept)
		}
	}
}

// grpcPlace is place for the merged gRPC mock with the given id.
func (m *merger) grpcPlace(lg *config.GRPCConfig, id string) string {
	for _, svc := range lg.Services {
		for _, x := range svc.Mocks {
			if x.ID == id {
				return place("grpc", reflect.ValueOf(x), nil)
			}
		}
	}
	return ""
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
		// Only mocks are counted in the pack summary, and only they have a
		// place to report.
		isMock := keyField == "ID"
		var ports map[string]int
		if proto == "http" {
			ports = httpListenerPorts(m.local.Protocols.HTTP)
		}
		find := func(id string) reflect.Value {
			for k := 0; k < d.Len(); k++ {
				if d.Index(k).FieldByName(keyField).String() == id {
					return d.Index(k)
				}
			}
			return reflect.Value{}
		}
		for j := 0; j < s.Len(); j++ {
			item := s.Index(j)
			id := item.FieldByName(keyField).String()
			switch owner := m.origins[key][id]; {
			case id == "":
				d.Set(reflect.Append(d, item))
			case owner == originLocal:
				m.overrides(what, id, originLocal, label, place(proto, find(id), ports), place(proto, item, ports))
				if isMock {
					m.summary[label].Overridden++
				}
				continue
			case owner != "":
				existing := find(id)
				m.overrides(what, id, label, owner, place(proto, item, ports), place(proto, existing, ports))
				existing.Set(item)
				m.origins[key][id] = label
				if isMock {
					m.count(owner, proto, -1)
				}
			default:
				d.Set(reflect.Append(d, item))
				m.origins[key][id] = label
			}
			if isMock {
				m.count(label, proto, 1)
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
				m.overrides("scenario", s.ID, originLocal, pc.Label, "", "")
			case owner != "":
				for i := range m.local.Scenarios {
					if m.local.Scenarios[i].ID == s.ID {
						m.local.Scenarios[i] = s
					}
				}
				m.overrides("scenario", s.ID, pc.Label, owner, "", "")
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
		fw, err := checkFootprint(in.Pack.Manifest, cfg, label)
		if err != nil {
			return nil, nil, err
		}
		warnings = append(append(warnings, w...), fw...)
		out = append(out, PackConfig{Spec: in.Spec, Label: label, Config: cfg})
	}
	return out, warnings, nil
}
