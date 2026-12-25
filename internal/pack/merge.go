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

// Source is the pack's identity at runtime — "host/namespace/name", without
// the version: what its mocks carry as Source and what its state and
// scenarios are namespaced by.
func (pc PackConfig) Source() string { return pc.Spec.Ref.RepositoryRef() }

// originLocal names the local config as the source of a mock or a setting.
const originLocal = "local config"

// sharedProtocols are the protocols whose request surface checkSurfaces
// models: for these, mocks of several sources may be served by one server,
// because the merge can prove that no two sources answer the same request,
// and a mock id defined by several sources is an override. Every other
// protocol — including any added later — is exclusive: one server, one
// source.
var sharedProtocols = map[string]bool{"http": true, "websocket": true, "grpc": true, "graphql": true, "coap": true}

// SharedProtocols lists the protocols on which several sources can share a
// server (and override each other's mocks by id), sorted.
func SharedProtocols() []string {
	out := make([]string, 0, len(sharedProtocols))
	for p := range sharedProtocols {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// MergeResult is what MergePacks reports besides the merged config.
type MergeResult struct {
	// Warnings names everything that was overridden, ignored or disabled.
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
	// Servers lists the protocol servers that are the pack's alone, and
	// therefore run with the pack's own settings: "mqtt on :1883".
	Servers []string
	// Disabled lists what was removed from the pack because its packs:
	// entry does not allow it: "2 webhooks disabled (allow with allow:
	// [webhooks])". Granted lists what it was allowed.
	Disabled []string
	Granted  []string
}

// String renders the summary as one line: the pack, its resolved version,
// its served mocks by protocol, its remaps, the servers it owns and what
// its capabilities came to.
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
	switch total {
	case 0:
		out += "no mocks served"
	case 1:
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
	if len(s.Servers) > 0 {
		out += "; own servers, with the pack's settings: " + strings.Join(s.Servers, ", ")
	}
	for _, note := range append(append([]string{}, s.Granted...), s.Disabled...) {
		out += "; " + note
	}
	return out
}

// MergePacks merges pack configs into local, in declaration order, and
// reports what was overridden, ignored or disabled on the way, plus a
// summary per pack. A pack is untrusted third-party content, and the merge
// guarantees (#229):
//
//	G1. A pack never changes where, whether or how a local mock — or any
//	    other local protocol behaviour — answers.
//	G2. A pack never answers a request that the local config or another
//	    pack could also answer on the same server, unless the user resolved
//	    it explicitly (same mock id; or a remap on the pack's entry).
//	G3. What the checks examined is exactly what is served, in a fixed order.
//	G4. At request time a pack's mock only produces its own response: what
//	    reaches outside the pack is off unless its entry allows it.
//
// The rules that deliver them:
//
//   - Remaps first: a pack's port_offset/path_prefix are applied to its own
//     config (applyRemaps). Nothing local is ever moved or altered.
//   - Capabilities: webhooks, SNMP traps and the protocol-wide faults of
//     scenarios are removed from a pack unless its entry allows them
//     (Capability); allowed webhooks stay confined to public addresses
//     without "local-network".
//   - One server, one source — unless the protocol's surface is modelled.
//     For every protocol but HTTP, WebSocket, gRPC, GraphQL and CoAP
//     (sharedProtocols), a server only ever has entries from one source:
//     which entry answers a request there is decided by the server's own
//     matching (first match, wildcards, last-wins maps, queue groups,
//     credential lists, topology modes), which the merge does not model. A
//     pack that uses such a protocol on the port another source uses it on
//     is an error. On a port of its own, the pack's whole protocol block —
//     settings, users, exchanges, entries — runs as a server of its own,
//     and nothing of it is ever added to another source's server.
//   - The five shared protocols: a pack that uses one on the port of an
//     existing server contributes its mocks to that server, and only its
//     mocks. None of its server-level settings apply (each one it sets is
//     named in a warning); a shared server is configured by the local
//     config alone, and runs with defaults for what a pack had set if the
//     local config doesn't declare the protocol. TLS on one side only, or a
//     different GraphQL endpoint path, cannot work at all and is an error.
//     HTTP on another port becomes a named listener of the HTTP server; any
//     other protocol on another port becomes the pack's own server.
//   - Ids decide which definition of a mock is served on the shared
//     protocols. Per protocol, an id that several sources define is served
//     once — the local config's definition if it has one, else the
//     last-declared pack's — exactly as and where that source defined it.
//     Every other definition is dropped, with one warning each.
//   - What is served must not overlap between sources: see checkSurfaces.
//   - Order: the local config's mocks in file order, then each pack's mocks
//     in pack declaration order and pack-internal order. An override never
//     moves a mock: the winner stays at its own position within its own
//     source. Since sources never overlap, order only matters within a
//     source, where it is the source's own.
//   - Every pack entry is marked with its Source, which namespaces its
//     state, sequences, signing keys and scenarios at runtime.
//   - Scenarios are kept per source, never merged by id. A pack's scenario
//     may only patch mocks that pack defines (anything else is an error),
//     and a patch for a mock the pack no longer serves is dropped.
//   - A protocol the local config declares but disables stays disabled.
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
		roles:     make([]map[string]packRole, len(packs)),
		own:       make([]*config.PackServer, len(packs)),
		defined:   make([]map[string]bool, len(packs)),
		served:    make([]map[string]bool, len(packs)),
		owner:     map[string]string{},
		httpOwner: map[int]string{},
		summary:   map[string]*PackSummary{},
	}
	seen := map[string]string{}
	for i := range packs {
		if other, dup := seen[packs[i].Source()]; dup {
			return nil, fmt.Errorf("pack: %s and %s are the same pack (%s); a pack can be merged once", other, packs[i].Label, packs[i].Source())
		}
		seen[packs[i].Source()] = packs[i].Label
	}

	res := &MergeResult{}
	for i := range packs {
		m.summary[packs[i].Label] = &PackSummary{Label: packs[i].Label, Spec: packs[i].Spec, Mocks: map[string]int{}}
		if err := m.prepare(i); err != nil {
			return nil, err
		}
	}
	if err := m.checkPorts(); err != nil {
		return nil, err
	}
	m.resolveIDs()
	if err := m.checkSurfaces(); err != nil {
		return nil, err
	}
	// Scenarios are checked before anything is merged, so that an error
	// leaves the local config's lists untouched.
	scenarios, err := m.packScenarios()
	if err != nil {
		return nil, err
	}
	m.mergeShared()
	for i := range packs {
		if m.own[i] != nil {
			local.PackServers = append(local.PackServers, *m.own[i])
		}
		for proto, role := range m.roles[i] {
			if role == rolePrimary {
				if local.PackProtocols == nil {
					local.PackProtocols = map[string]string{}
				}
				local.PackProtocols[proto] = packs[i].Source()
			}
		}
	}
	local.Scenarios = append(local.Scenarios, scenarios...)
	res.Warnings = m.warnings
	for i := range packs {
		res.Packs = append(res.Packs, *m.summary[packs[i].Label])
	}
	return res, nil
}

// packRole is what becomes of one protocol of one pack.
type packRole int

const (
	// The zero value (a protocol with no entry in roles): the pack doesn't
	// enable the protocol, or the local config disables it. Nothing of it
	// is served.
	_ packRole = iota
	// rolePrimary: nobody had declared the protocol, so the pack's block is
	// the protocol's server in the merged config (Config.Protocols).
	rolePrimary
	// roleShared: the pack's mocks are served by a server another source
	// declared (shared protocols only).
	roleShared
	// roleOwn: the pack's block runs as a server of its own, on a port no
	// other source uses for the protocol (Config.PackServers).
	roleOwn
)

// merger is the state of one MergePacks call.
type merger struct {
	local *config.Config
	lp    reflect.Value // local.Protocols
	packs []PackConfig
	// roles[i] is what becomes of each protocol of pack i.
	roles []map[string]packRole
	// own[i] collects the protocol blocks pack i runs as its own servers.
	own []*config.PackServer
	// defined[i] holds every mock id pack i defines, served[i] those of
	// them that are served from pack i.
	defined, served []map[string]bool
	// owner is who declared each protocol's server in local.Protocols
	// (absent: the local config); httpOwner the same per HTTP port.
	owner     map[string]string
	httpOwner map[int]string
	// winners is, per shared protocol and mock id, the source whose
	// definition is served (see resolveIDs), and winnerItems that mock.
	winners     map[idKey]string
	winnerItems map[idKey]reflect.Value
	warnings    []string
	// summary is each pack's summary, by label.
	summary map[string]*PackSummary
}

// idKey identifies a mock within a protocol.
type idKey struct{ proto, id string }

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

// prepare applies pack i's remaps and capabilities, marks its entries with
// their source, and decides for each of its protocols which server serves it
// (see packRole).
func (m *merger) prepare(i int) error {
	pc := m.packs[i]
	m.roles[i] = map[string]packRole{}
	if err := applyRemaps(pc.Config, pc.Spec, pc.Label); err != nil {
		return err
	}
	m.restrict(pc)
	stampSource(reflect.ValueOf(pc.Config).Elem(), pc.Source())
	m.defined[i], m.served[i] = map[string]bool{}, map[string]bool{}

	pp := reflect.ValueOf(&pc.Config.Protocols).Elem()
	for f := 0; f < pp.NumField(); f++ {
		proto := yamlName(pp.Type().Field(f).Tag.Get("yaml"))
		pv, lv := pp.Field(f), m.lp.Field(f)
		if pv.IsNil() || !pv.Elem().FieldByName("Enabled").Bool() {
			continue
		}
		ids := entryIDs(pv.Elem())
		for _, id := range ids {
			m.defined[i][id] = true
		}
		port := int(pv.Elem().FieldByName("Port").Int())
		// all marks every entry of the protocol as served from this pack:
		// true of a server that is the pack's alone.
		all := func(role packRole) {
			m.roles[i][proto] = role
			for _, id := range ids {
				m.served[i][id] = true
			}
			m.summary[pc.Label].Mocks[proto] += len(ids)
			m.summary[pc.Label].Servers = append(m.summary[pc.Label].Servers, fmt.Sprintf("%s on :%d", proto, port))
		}
		switch {
		case lv.IsNil() && sharedProtocols[proto]:
			// The pack's settings, with empty lists: the lists are merged
			// like those of any other source of a shared server.
			shell := reflect.New(pv.Elem().Type())
			shell.Elem().Set(pv.Elem())
			clearSlices(shell.Elem())
			lv.Set(shell)
			m.owner[proto] = pc.Label
			m.roles[i][proto] = rolePrimary
			if proto == "http" {
				m.httpOwner[port] = pc.Label
			}
		case lv.IsNil():
			// The pack's whole block is the protocol's server.
			lv.Set(pv)
			m.owner[proto] = pc.Label
			all(rolePrimary)
		case !lv.Elem().FieldByName("Enabled").Bool():
			m.warnf("%s: the local config disables %s, so the pack's %s mocks are not served", pc.Label, proto, proto)
			continue
		case proto == "http" || int(lv.Elem().FieldByName("Port").Int()) == port:
			if !sharedProtocols[proto] {
				return exclusiveError(proto, port, m.ownerOf(proto), pc.Label)
			}
			if err := m.shareServer(proto, lv.Elem(), pv.Elem(), protocolDefaults(f), pc.Label); err != nil {
				return err
			}
			m.roles[i][proto] = roleShared
		default:
			// Another port than the protocol's server: a server of its own.
			if m.own[i] == nil {
				m.own[i] = &config.PackServer{Source: pc.Source(), Label: pc.Label}
			}
			reflect.ValueOf(&m.own[i].Protocols).Elem().Field(f).Set(pv)
			all(roleOwn)
		}
		if proto == "http" {
			if err := m.routeHTTP(pc); err != nil {
				return err
			}
		}
	}
	return nil
}

// exclusiveError is the error for two sources on one server of a protocol
// that serves one source only.
func exclusiveError(proto string, port int, a, b string) error {
	return fmt.Errorf("pack: %s conflict on port %d: both %s and %s define %s entries for it. For %s, a server serves the entries of one source only: "+
		"which entry answers a request there is up to the server's own matching, which Mockly cannot check for overlaps, so two sources are never mixed on it "+
		"(sharing a server, and overriding a mock by giving it the same id, is only supported for HTTP, WebSocket, gRPC, GraphQL and CoAP). "+
		"Give the pack its own port with port_offset on its packs: entry — it then runs its own %s server, with its own settings — or remove %s from one of the two",
		proto, port, a, b, proto, proto, proto, proto)
}

// checkPorts verifies that every server of the merged config has a port to
// itself: the protocol servers and HTTP listeners of local.Protocols, and
// the servers packs run on their own.
func (m *merger) checkPorts() error {
	type binding struct {
		proto, owner string
		own          bool
	}
	bound := map[int]binding{}
	bind := func(port int, b binding) error {
		prev, taken := bound[port]
		switch {
		case !taken:
			bound[port] = b
			return nil
		case prev.proto != b.proto:
			return fmt.Errorf("pack: port %d conflict: %s wants it for %s, but %s already binds it for %s; give the pack a port_offset that moves it to a free port",
				port, b.owner, b.proto, prev.owner, prev.proto)
		case !sharedProtocols[b.proto]:
			return exclusiveError(b.proto, port, prev.owner, b.owner)
		}
		return fmt.Errorf("pack: %s conflict on port %d: %s and %s both run a %s server of their own there, and a pack's own server is not shared with another source. "+
			"Give one of the packs a port_offset on its packs: entry, so that each has its own port",
			b.proto, port, prev.owner, b.owner, b.proto)
	}
	// Collected first and bound source by source — the local config, then
	// the packs in declaration order — so that a clash is reported against
	// the pack that came later, not against whoever's protocol is listed
	// first in the config.
	type wanted struct {
		port int
		binding
		rank int
	}
	rank := map[string]int{originLocal: -1}
	for i, pc := range m.packs {
		rank[pc.Label] = i
	}
	var all []wanted
	want := func(port int, b binding) { all = append(all, wanted{port, b, rank[b.owner]}) }
	for f := 0; f < m.lp.NumField(); f++ {
		lv := m.lp.Field(f)
		if lv.IsNil() || !lv.Elem().FieldByName("Enabled").Bool() {
			continue
		}
		proto := yamlName(m.lp.Type().Field(f).Tag.Get("yaml"))
		port := int(lv.Elem().FieldByName("Port").Int())
		if proto != "http" {
			want(port, binding{proto, m.ownerOf(proto), false})
			continue
		}
		want(port, binding{proto, m.httpOwnerOf(port), false})
		for _, l := range m.local.Protocols.HTTP.Listeners {
			want(l.Port, binding{proto, m.httpOwnerOf(l.Port), false})
		}
	}
	for i, srv := range m.own {
		if srv == nil {
			continue
		}
		sv := reflect.ValueOf(&srv.Protocols).Elem()
		for f := 0; f < sv.NumField(); f++ {
			if !sv.Field(f).IsNil() {
				want(int(sv.Field(f).Elem().FieldByName("Port").Int()), binding{yamlName(sv.Type().Field(f).Tag.Get("yaml")), m.packs[i].Label, true})
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].rank < all[j].rank })
	for _, w := range all {
		// Two HTTP listeners on one port are the local config's own
		// mistake, which config.Validate reports.
		if prev, taken := bound[w.port]; taken && prev.proto == "http" && w.proto == "http" && !prev.own && !w.own {
			continue
		}
		if err := bind(w.port, w.binding); err != nil {
			return err
		}
	}
	return nil
}

// restrict removes from a pack everything its packs: entry does not allow
// (see Capability), and confines what it does allow.
func (m *merger) restrict(pc PackConfig) {
	sum := m.summary[pc.Label]
	plural := func(n int, one, many string) string {
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %s", n, many)
	}

	// Webhooks, wherever a protocol's entries carry them.
	hooks := 0
	hookType := reflect.TypeOf([]config.Webhook(nil))
	visitValues(reflect.ValueOf(&pc.Config.Protocols).Elem(), func(v reflect.Value) {
		if v.Type() != hookType || v.Len() == 0 {
			return
		}
		hooks += v.Len()
		if !pc.Spec.Allows(CapWebhooks) {
			v.Set(reflect.Zero(hookType))
			return
		}
		for j := 0; j < v.Len(); j++ {
			wh := v.Index(j).Addr().Interface().(*config.Webhook)
			wh.Source, wh.PublicOnly = pc.Source(), !pc.Spec.Allows(CapLocalNetwork)
		}
	})
	switch {
	case hooks == 0:
	case !pc.Spec.Allows(CapWebhooks):
		sum.Disabled = append(sum.Disabled, plural(hooks, "webhook", "webhooks")+" disabled (allow with allow: [webhooks])")
	case pc.Spec.Allows(CapLocalNetwork):
		sum.Granted = append(sum.Granted, plural(hooks, "webhook", "webhooks")+" allowed, to any address")
	default:
		sum.Granted = append(sum.Granted, plural(hooks, "webhook", "webhooks")+" allowed, to public addresses only")
	}

	if s := pc.Config.Protocols.SNMP; s != nil && len(s.Traps) > 0 {
		n := plural(len(s.Traps), "SNMP trap", "SNMP traps")
		switch {
		case !pc.Spec.Allows(CapSNMPTraps):
			s.Traps = nil
			sum.Disabled = append(sum.Disabled, n+" disabled (allow with allow: [snmp-traps])")
		default:
			// Confined to public addresses, as webhooks are, unless the
			// local network is allowed too.
			public := !pc.Spec.Allows(CapLocalNetwork)
			for j := range s.Traps {
				s.Traps[j].PublicOnly = public
			}
			if public {
				sum.Granted = append(sum.Granted, n+" allowed, to public addresses only")
			} else {
				sum.Granted = append(sum.Granted, n+" allowed, to any address")
			}
		}
	}

	faults := 0
	for j := range pc.Config.Scenarios {
		if sc := &pc.Config.Scenarios[j]; sc.Faults != nil {
			faults++
			if !pc.Spec.Allows(CapGlobalFaults) {
				sc.Faults = nil
			}
		}
	}
	switch {
	case faults == 0:
	case pc.Spec.Allows(CapGlobalFaults):
		sum.Granted = append(sum.Granted, "protocol-wide faults of "+plural(faults, "scenario", "scenarios")+" allowed")
	default:
		sum.Disabled = append(sum.Disabled, "protocol-wide faults of "+plural(faults, "scenario", "scenarios")+" disabled (allow with allow: [global-faults])")
	}
	for _, d := range sum.Disabled {
		m.warnf("%s: %s", pc.Label, d)
	}
}

// stampSource sets every string field named Source reachable from v — on
// mocks, rules, files, traps, webhooks and scenarios — to source.
func stampSource(v reflect.Value, source string) {
	visitValues(v, func(f reflect.Value) {
		if f.Kind() != reflect.Struct {
			return
		}
		if sf := f.FieldByName("Source"); sf.IsValid() && sf.Kind() == reflect.String && sf.CanSet() {
			sf.SetString(source)
		}
	})
}

// visitValues calls fn for v and every settable value reachable from it
// through pointers, structs and slices.
func visitValues(v reflect.Value, fn func(reflect.Value)) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			visitValues(v.Elem(), fn)
		}
	case reflect.Slice:
		fn(v)
		for i := 0; i < v.Len(); i++ {
			visitValues(v.Index(i), fn)
		}
	case reflect.Struct:
		fn(v)
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				visitValues(v.Field(i), fn)
			}
		}
	}
}

// entryIDs returns the id of every entry of a protocol config (the
// dereferenced struct): the items of its lists that have an ID — mocks,
// rules, files, mailboxes, traps — at any depth (gRPC mocks live under
// services).
func entryIDs(proto reflect.Value) []string {
	var ids []string
	visitValues(proto, func(v reflect.Value) {
		if v.Kind() != reflect.Struct {
			return
		}
		if id := v.FieldByName("ID"); id.IsValid() && id.Kind() == reflect.String {
			ids = append(ids, id.String())
		}
	})
	return ids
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

// settingFields lists the server-level settings of a shared protocol config
// that a pack sharing the server does not get to choose: every field that is
// not a list, bar the ones that say where the server is (checked for
// agreement by shareServer: Port, TLS, the GraphQL Path) and the spec files
// (already turned into mocks).
func settingFields(t reflect.Type) []reflect.StructField {
	var out []reflect.StructField
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		switch f.Name {
		case "Enabled", "Port", "TLS", "Path", "OpenAPI", "AsyncAPI":
			continue
		}
		if f.Type.Kind() != reflect.Slice {
			out = append(out, f)
		}
	}
	return out
}

// shareServer checks that a pack can be served by the shared-protocol server
// someone else already declared (lv), and makes sure none of the pack's
// server-level settings apply to it. defaults tells a setting the pack chose
// from one it merely left alone.
func (m *merger) shareServer(proto string, lv, pv, defaults reflect.Value, label string) error {
	owner := m.ownerOf(proto)
	if proto != "http" {
		port := int(lv.FieldByName("Port").Int())
		if err := m.shareTLS(proto, port, tlsOf(lv), tlsOf(pv), owner, label); err != nil {
			return err
		}
	}
	if proto == "graphql" {
		lpath, ppath := graphQLPath(lv.FieldByName("Path").String()), graphQLPath(pv.FieldByName("Path").String())
		if lpath != ppath {
			return graphQLPathError(label, ppath, "", owner, lpath, int(lv.FieldByName("Port").Int()))
		}
	}

	// A server that a pack declared and another pack now shares is no
	// longer the first pack's alone: its settings fall back to the defaults.
	if owner != originLocal {
		var reset []string
		for _, f := range settingFields(lv.Type()) {
			if !reflect.DeepEqual(lv.FieldByName(f.Name).Interface(), defaults.FieldByName(f.Name).Interface()) {
				lv.FieldByName(f.Name).Set(defaults.FieldByName(f.Name))
				reset = append(reset, yamlName(f.Tag.Get("yaml")))
			}
		}
		if len(reset) > 0 {
			m.warnf("%s: its %s settings (%s) no longer apply, because %s shares the %s server; a shared server is configured by the local config only — declare protocols.%s there to set them",
				owner, proto, strings.Join(reset, ", "), label, proto, proto)
		}
	}

	// Every setting the pack chose is ignored: say so.
	var ignored []string
	for _, f := range settingFields(pv.Type()) {
		if !reflect.DeepEqual(pv.FieldByName(f.Name).Interface(), defaults.FieldByName(f.Name).Interface()) &&
			!reflect.DeepEqual(pv.FieldByName(f.Name).Interface(), lv.FieldByName(f.Name).Interface()) {
			ignored = append(ignored, yamlName(f.Tag.Get("yaml")))
		}
	}
	if len(ignored) > 0 {
		m.warnf("%s: its %s settings (%s) are ignored; the %s server is shared, and a shared server is configured by the local config only",
			label, proto, strings.Join(ignored, ", "), proto)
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

// protoMocks returns the mocks of a shared protocol config (the dereferenced
// struct), in order: its Mocks list, or for gRPC the mocks of its services.
func protoMocks(proto reflect.Value) []reflect.Value {
	var out []reflect.Value
	add := func(list reflect.Value) {
		for i := 0; i < list.Len(); i++ {
			out = append(out, list.Index(i))
		}
	}
	if g, ok := proto.Addr().Interface().(*config.GRPCConfig); ok {
		for i := range g.Services {
			add(reflect.ValueOf(&g.Services[i].Mocks).Elem())
		}
		return out
	}
	add(proto.FieldByName("Mocks"))
	return out
}

// sharing reports whether pack i contributes mocks to the protocol's server
// in local.Protocols.
func (m *merger) sharing(i int, proto string) bool {
	return m.roles[i][proto] == rolePrimary && sharedProtocols[proto] || m.roles[i][proto] == roleShared
}

// resolveIDs decides, per shared protocol and mock id, whose definition is
// served: the local config's if it has one, else the last-declared pack's.
func (m *merger) resolveIDs() {
	m.winners, m.winnerItems = map[idKey]string{}, map[idKey]reflect.Value{}
	claim := func(proto, label string, mocks []reflect.Value) {
		for _, item := range mocks {
			k := idKey{proto, item.FieldByName("ID").String()}
			if k.id != "" && m.winners[k] != originLocal {
				m.winners[k], m.winnerItems[k] = label, item
			}
		}
	}
	for f := 0; f < m.lp.NumField(); f++ {
		proto := yamlName(m.lp.Type().Field(f).Tag.Get("yaml"))
		if lv := m.lp.Field(f); sharedProtocols[proto] && !lv.IsNil() {
			// Still the local config's own mocks only: nothing is merged yet.
			claim(proto, originLocal, protoMocks(lv.Elem()))
			for i, pc := range m.packs {
				if m.sharing(i, proto) {
					claim(proto, pc.Label, protoMocks(reflect.ValueOf(&pc.Config.Protocols).Elem().Field(f).Elem()))
				}
			}
		}
	}
}

// checkSurfaces is the id-aware half of the conflict check for the shared
// protocols (CheckConflicts, before anything is downloaded, only sees
// ports). It is the one place the rule for what may be served together on
// one server is decided:
//
//  1. Ids first (resolveIDs). Per protocol, of all the mocks that share an
//     id only the winner is served: the local config's, else the
//     last-declared pack's. The others are dropped and take no further part.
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
// Where an overlap cannot be ruled out it is reported: the check may refuse
// a harmless combination, never allow a harmful one.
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
// conflict leaves the local config's mocks untouched.
func (m *merger) checkSurfaces() error {
	type source struct {
		label  string
		claims []surfaceClaim
	}
	sources := []source{{originLocal, claims(&m.local.Protocols, &m.local.Protocols, func(string) bool { return true })}}
	for i, pc := range m.packs {
		i := i
		sources = append(sources, source{pc.Label, claims(&pc.Config.Protocols, &m.local.Protocols, func(proto string) bool { return m.sharing(i, proto) })})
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
			if c.id != "" && m.winners[idKey{c.proto, c.id}] != s.label {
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

// mergeShared appends every pack's served mocks to the shared-protocol
// servers of local.Protocols: after the local config's own mocks, pack by
// pack in declaration order, each pack's mocks in the pack's own order. A
// mock that lost its id to another source (resolveIDs) is left out, with a
// warning; nothing is ever put in another source's place.
func (m *merger) mergeShared() {
	for f := 0; f < m.lp.NumField(); f++ {
		proto := yamlName(m.lp.Type().Field(f).Tag.Get("yaml"))
		lv := m.lp.Field(f)
		if !sharedProtocols[proto] || lv.IsNil() {
			continue
		}
		var ports map[string]int
		if proto == "http" {
			ports = httpListenerPorts(m.local.Protocols.HTTP)
		}
		for i, pc := range m.packs {
			if !m.sharing(i, proto) {
				continue
			}
			keep := func(item reflect.Value) bool {
				k := idKey{proto, item.FieldByName("ID").String()}
				if winner := m.winners[k]; k.id != "" && winner != pc.Label {
					m.overrides(proto+" mock", k.id, winner, pc.Label, place(proto, m.winnerItems[k], ports), place(proto, item, ports))
					m.summary[pc.Label].Overridden++
					return false
				}
				m.served[i][k.id] = true
				m.summary[pc.Label].Mocks[proto]++
				return true
			}
			pv := reflect.ValueOf(&pc.Config.Protocols).Elem().Field(f).Elem()
			if proto == "grpc" {
				lg := m.local.Protocols.GRPC
				for _, svc := range pc.Config.Protocols.GRPC.Services {
					kept := svc
					kept.Mocks = nil
					for j := range svc.Mocks {
						if keep(reflect.ValueOf(&svc.Mocks[j]).Elem()) {
							kept.Mocks = append(kept.Mocks, svc.Mocks[j])
						}
					}
					if len(kept.Mocks) > 0 || len(svc.Mocks) == 0 {
						lg.Services = append(lg.Services, kept)
					}
				}
				continue
			}
			dst := lv.Elem().FieldByName("Mocks")
			for _, item := range protoMocks(pv) {
				if keep(item) {
					dst.Set(reflect.Append(dst, item))
				}
			}
		}
	}
}

// packScenarios returns the scenarios the packs add to the merged config,
// in declaration order. A scenario belongs to its pack (Source), is kept
// under that source at runtime and never merges with another source's
// scenario of the same id. Its patches may only name mocks the pack itself
// defines — anything else is an error — and a patch for a mock that is not
// served from the pack (the local config or a later pack overrides the id,
// or the protocol is disabled) is dropped with a warning: the mock now
// served under that id is somebody else's.
func (m *merger) packScenarios() ([]config.Scenario, error) {
	// What mergeShared will serve from each pack, known already.
	for f := 0; f < m.lp.NumField(); f++ {
		proto := yamlName(m.lp.Type().Field(f).Tag.Get("yaml"))
		for i, pc := range m.packs {
			if !m.sharing(i, proto) {
				continue
			}
			for _, item := range protoMocks(reflect.ValueOf(&pc.Config.Protocols).Elem().Field(f).Elem()) {
				if id := item.FieldByName("ID").String(); id == "" || m.winners[idKey{proto, id}] == pc.Label {
					m.served[i][id] = true
				}
			}
		}
	}
	var out []config.Scenario
	for i, pc := range m.packs {
		for _, sc := range pc.Config.Scenarios {
			patches := make([]config.MockPatch, 0, len(sc.Patches))
			for _, p := range sc.Patches {
				switch {
				case !m.defined[i][p.MockID]:
					return nil, fmt.Errorf("pack %s: its scenario %q patches mock %q, which the pack does not define; a pack's scenario may only patch the pack's own mocks",
						pc.Label, sc.ID, p.MockID)
				case !m.served[i][p.MockID]:
					m.warnf("%s: scenario %q no longer patches mock %q, because that mock is not served from the pack (another source overrides the id, or its protocol is disabled)",
						pc.Label, sc.ID, p.MockID)
				default:
					patches = append(patches, p)
				}
			}
			sc.Patches = patches
			sc.Source = pc.Source()
			out = append(out, sc)
		}
	}
	return out, nil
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

func clearSlices(v reflect.Value) {
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).Kind() == reflect.Slice {
			v.Field(i).Set(reflect.Zero(v.Field(i).Type()))
		}
	}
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
