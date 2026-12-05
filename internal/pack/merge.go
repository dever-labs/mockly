package pack

import (
	"fmt"
	"reflect"

	"github.com/dever-labs/mockly/internal/config"
)

// PackConfig is one installed pack's loaded config (see LoadPackConfig),
// ready to merge, with the packs: entry that pulled it in.
type PackConfig struct {
	Spec   Spec
	Label  string // "host/namespace/name:resolved_tag", for messages
	Config *config.Config
}

// originLocal marks a mock id defined by the local config.
const originLocal = "local config"

// MergePacks merges pack configs into local, in declaration order, and
// returns warnings for every mock one pack overrode in another. Rules (#229):
//
//   - local always wins: a pack mock whose id the local config already
//     defines is dropped;
//   - between packs, the later-declared pack wins on an id collision, with a
//     warning naming both packs;
//   - a pack's port_offset/path_prefix are applied to its own config first;
//   - a protocol the local config doesn't declare is taken from the pack; one
//     it declares but disables stays disabled;
//   - a protocol both use must be on the same port — Mockly runs one server
//     per protocol — except HTTP, where a pack on another port gets its own
//     named listener; protocol settings (TLS, limits, ...) come from whoever
//     declared the protocol first;
//   - scenarios merge by id under the same precedence.
//
// Pack configs are modified in place. The result should be validated with
// config.Validate before use.
func MergePacks(local *config.Config, packs []PackConfig) ([]string, error) {
	origins := map[string]map[string]string{}
	recordOrigins(origins, &local.Protocols, originLocal)
	scenarioOrigin := map[string]string{}
	for _, s := range local.Scenarios {
		scenarioOrigin[s.ID] = originLocal
	}

	var warnings []string
	lp := reflect.ValueOf(&local.Protocols).Elem()
	for _, pc := range packs {
		applyRemaps(pc.Config, pc.Spec)
		pp := reflect.ValueOf(&pc.Config.Protocols).Elem()
		for i := 0; i < pp.NumField(); i++ {
			proto := yamlName(pp.Type().Field(i).Tag.Get("yaml"))
			pv, lv := pp.Field(i), lp.Field(i)
			if pv.IsNil() || !pv.Elem().FieldByName("Enabled").Bool() {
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
			case !lv.Elem().FieldByName("Enabled").Bool():
				warnings = append(warnings, fmt.Sprintf("%s: the local config disables %s, so the pack's %s mocks are not served", pc.Label, proto, proto))
				continue
			case proto != "http":
				lport, pport := lv.Elem().FieldByName("Port").Int(), pv.Elem().FieldByName("Port").Int()
				if lport != pport {
					return nil, fmt.Errorf("%s wants %s on port %d, but %s is already served on port %d; Mockly runs one %s server, so give the pack a port_offset that lines them up",
						pc.Label, proto, pport, proto, lport, proto)
				}
			}

			var w []string
			switch proto {
			case "http":
				w = mergeHTTP(local.Protocols.HTTP, pc.Config.Protocols.HTTP, pc, origins)
			case "grpc":
				w = mergeGRPC(local.Protocols.GRPC, pc.Config.Protocols.GRPC, pc.Label, origins)
			default:
				w = mergeLists(lv.Elem(), pv.Elem(), proto, pc.Label, origins, nil)
			}
			warnings = append(warnings, w...)
		}

		for _, s := range pc.Config.Scenarios {
			switch owner := scenarioOrigin[s.ID]; {
			case owner == originLocal:
			case owner != "":
				for i := range local.Scenarios {
					if local.Scenarios[i].ID == s.ID {
						local.Scenarios[i] = s
					}
				}
				warnings = append(warnings, fmt.Sprintf("scenario %q from %s overrides the one from %s", s.ID, pc.Label, owner))
				scenarioOrigin[s.ID] = pc.Label
			default:
				local.Scenarios = append(local.Scenarios, s)
				scenarioOrigin[s.ID] = pc.Label
			}
		}
	}
	return warnings, nil
}

// applyRemaps shifts every port a pack binds by its port_offset and prefixes
// the literal paths it serves with its path_prefix — exactly the surfaces the
// conflict pre-check remapped (see remappedSurfaces), so what was checked is
// what gets served.
func applyRemaps(cfg *config.Config, spec Spec) {
	p := &cfg.Protocols
	if off := spec.PortOffset; off != 0 {
		v := reflect.ValueOf(p).Elem()
		for i := 0; i < v.NumField(); i++ {
			if pv := v.Field(i); !pv.IsNil() {
				port := pv.Elem().FieldByName("Port")
				port.SetInt(port.Int() + int64(off))
			}
		}
		if p.HTTP != nil {
			for i := range p.HTTP.Listeners {
				p.HTTP.Listeners[i].Port += off
			}
		}
		if p.FTP != nil && p.FTP.PassivePortStart > 0 {
			p.FTP.PassivePortStart += off
		}
	}
	if pre := spec.PathPrefix; pre != "" {
		if p.HTTP != nil {
			for i := range p.HTTP.Mocks {
				if r := &p.HTTP.Mocks[i].Request; r.PathRegex == "" {
					r.Path = pre + r.Path
				}
			}
		}
		if p.WebSocket != nil {
			for i := range p.WebSocket.Mocks {
				if m := &p.WebSocket.Mocks[i]; m.Path != "" {
					m.Path = pre + m.Path
				}
			}
		}
		if p.GraphQL != nil {
			path := p.GraphQL.Path
			if path == "" {
				path = "/graphql"
			}
			p.GraphQL.Path = pre + path
		}
	}
}

// mergeHTTP routes the pack's mocks onto the local HTTP server: a pack port
// that matches the default port or an existing listener reuses it; any other
// port becomes a new named listener ("pack-<name>[-<listener>]").
func mergeHTTP(lh, ph *config.HTTPConfig, pc PackConfig, origins map[string]map[string]string) []string {
	used := map[string]bool{}
	for _, l := range lh.Listeners {
		used[l.Name] = true
	}
	target := func(port int, tls *config.TLSConfig, name string) string {
		if lh.Port == port {
			return ""
		}
		for _, l := range lh.Listeners {
			if l.Port == port {
				return l.Name
			}
		}
		base := name
		for n := 2; used[name]; n++ {
			name = fmt.Sprintf("%s-%d", base, n)
		}
		used[name] = true
		lh.Listeners = append(lh.Listeners, config.HTTPListener{Name: name, Port: port, TLS: tls})
		return name
	}
	base := "pack-" + pc.Spec.Ref.Name
	route := map[string]string{"": target(ph.Port, ph.TLS, base)}
	for _, l := range ph.Listeners {
		route[l.Name] = target(l.Port, l.TLS, base+"-"+l.Name)
	}
	for i := range ph.Mocks {
		if to, ok := route[ph.Mocks[i].Listener]; ok {
			ph.Mocks[i].Listener = to
		}
	}
	return mergeLists(reflect.ValueOf(lh).Elem(), reflect.ValueOf(ph).Elem(), "http", pc.Label, origins, map[string]bool{"Listeners": true})
}

// mergeGRPC merges gRPC services. Mock ids are unique across all services,
// so precedence is applied to mocks wherever they live.
func mergeGRPC(lg, pg *config.GRPCConfig, label string, origins map[string]map[string]string) []string {
	key := "grpc.Mocks"
	if origins[key] == nil {
		origins[key] = map[string]string{}
	}
	var warnings []string
	for _, svc := range pg.Services {
		kept := svc
		kept.Mocks = nil
		for _, m := range svc.Mocks {
			switch owner := origins[key][m.ID]; {
			case m.ID == "":
			case owner == originLocal:
				continue
			case owner != "":
				for si := range lg.Services {
					ms := lg.Services[si].Mocks[:0]
					for _, x := range lg.Services[si].Mocks {
						if x.ID != m.ID {
							ms = append(ms, x)
						}
					}
					lg.Services[si].Mocks = ms
				}
				warnings = append(warnings, fmt.Sprintf("grpc mock %q from %s overrides the one from %s", m.ID, label, owner))
			}
			if m.ID != "" {
				origins[key][m.ID] = label
			}
			kept.Mocks = append(kept.Mocks, m)
		}
		if len(kept.Mocks) > 0 || len(svc.Mocks) == 0 {
			lg.Services = append(lg.Services, kept)
		}
	}
	return warnings
}

// mergeLists merges every slice field of a protocol config (dst, src are the
// dereferenced structs):
//
//   - items with an ID field: by id, local wins, later pack wins over an
//     earlier one (with a warning);
//   - items with a Name field (e.g. AMQP exchanges): by name, first wins;
//   - anything else (users, bindings, ...): appended unless an identical item
//     is already there.
func mergeLists(dst, src reflect.Value, proto, label string, origins map[string]map[string]string, skip map[string]bool) []string {
	var warnings []string
	t := src.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Type.Kind() != reflect.Slice || skip[f.Name] || f.Type.Elem().Kind() != reflect.Struct {
			continue
		}
		d, s := dst.Field(i), src.Field(i)
		elem := f.Type.Elem()
		switch {
		case hasStringField(elem, "ID"):
			key := proto + "." + f.Name
			if origins[key] == nil {
				origins[key] = map[string]string{}
			}
			for j := 0; j < s.Len(); j++ {
				item := s.Index(j)
				id := item.FieldByName("ID").String()
				switch owner := origins[key][id]; {
				case id == "":
					d.Set(reflect.Append(d, item))
				case owner == originLocal:
				case owner != "":
					for k := 0; k < d.Len(); k++ {
						if d.Index(k).FieldByName("ID").String() == id {
							d.Index(k).Set(item)
						}
					}
					warnings = append(warnings, fmt.Sprintf("%s mock %q from %s overrides the one from %s", proto, id, label, owner))
					origins[key][id] = label
				default:
					d.Set(reflect.Append(d, item))
					origins[key][id] = label
				}
			}
		case hasStringField(elem, "Name"):
			for j := 0; j < s.Len(); j++ {
				if !containsBy(d, s.Index(j), "Name") {
					d.Set(reflect.Append(d, s.Index(j)))
				}
			}
		default:
			for j := 0; j < s.Len(); j++ {
				if !containsEqual(d, s.Index(j)) {
					d.Set(reflect.Append(d, s.Index(j)))
				}
			}
		}
	}
	return warnings
}

// recordOrigins marks every mock id already in p as owned by origin.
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
			if f.Type.Kind() != reflect.Slice || f.Type.Elem().Kind() != reflect.Struct || !hasStringField(f.Type.Elem(), "ID") {
				continue
			}
			key := proto + "." + f.Name
			if origins[key] == nil {
				origins[key] = map[string]string{}
			}
			for k := 0; k < s.Field(j).Len(); k++ {
				if id := s.Field(j).Index(k).FieldByName("ID").String(); id != "" {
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

func containsBy(list, item reflect.Value, field string) bool {
	want := item.FieldByName(field).String()
	for i := 0; i < list.Len(); i++ {
		if list.Index(i).FieldByName(field).String() == want {
			return true
		}
	}
	return false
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
