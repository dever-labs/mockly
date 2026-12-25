package pack

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/dever-labs/mockly/internal/config"
)

// checkPackRules enforces what a pack's config must satisfy on top of being
// a valid config — the properties the merge relies on to keep packs apart
// from the local config and from each other:
//
//   - every entry has an id (mocks, rules, files, mailboxes, traps — in
//     every protocol — and scenarios), unique within its list: ids are how
//     the user overrides an entry and how everything kept per mock is keyed;
//   - a WebSocket path is a simple one (config.SimpleWebSocketPath): plain
//     segments and "{name}" parameters, optionally ending in "/*". What
//     such a path matches is known exactly, which the overlap check needs;
//   - a gRPC mock names its method.
//
// LoadPackConfig applies it, so `mockly pack` refuses to build a pack that
// breaks a rule, and `mockly start` refuses to load one.
func checkPackRules(cfg *config.Config, label string) error {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	pv := reflect.ValueOf(&cfg.Protocols).Elem()
	for i := 0; i < pv.NumField(); i++ {
		if pv.Field(i).IsNil() {
			continue
		}
		proto := yamlName(pv.Type().Field(i).Tag.Get("yaml"))
		seen := map[string]bool{}
		var walk func(path string, v reflect.Value)
		walk = func(path string, v reflect.Value) {
			t := v.Type()
			for j := 0; j < t.NumField(); j++ {
				f := v.Field(j)
				if f.Kind() != reflect.Slice || f.Type().Elem().Kind() != reflect.Struct {
					continue
				}
				list := path + "." + yamlName(t.Field(j).Tag.Get("yaml"))
				_, hasID := f.Type().Elem().FieldByName("ID")
				for k := 0; k < f.Len(); k++ {
					item := fmt.Sprintf("%s[%d]", list, k)
					if hasID {
						switch id := f.Index(k).FieldByName("ID").String(); {
						case id == "":
							add("%s has no id", item)
						case seen[id]:
							add("%s: id %q is used twice in protocols.%s", item, id, proto)
						default:
							seen[id] = true
						}
					}
					walk(item, f.Index(k))
				}
			}
		}
		walk("protocols."+proto, pv.Field(i).Elem())
	}
	seen := map[string]bool{}
	for i, sc := range cfg.Scenarios {
		switch {
		case sc.ID == "":
			add("scenarios[%d] has no id", i)
		case seen[sc.ID]:
			add("scenarios[%d]: id %q is used twice", i, sc.ID)
		}
		seen[sc.ID] = true
	}
	if ws := cfg.Protocols.WebSocket; ws != nil {
		for i, m := range ws.Mocks {
			if err := config.SimpleWebSocketPath(m.Path); err != nil {
				add("protocols.websocket.mocks[%d] (%q): %v", i, m.ID, err)
			}
		}
	}
	if g := cfg.Protocols.GRPC; g != nil {
		for i, svc := range g.Services {
			for j, m := range svc.Mocks {
				if m.Method == "" {
					add("protocols.grpc.services[%d].mocks[%d] (%q) has no method", i, j, m.ID)
				}
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("pack %s breaks the rules for packs (every entry of a pack needs an id that is unique in its protocol, WebSocket paths must be simple, gRPC mocks need a method):\n  - %s",
		label, strings.Join(problems, "\n  - "))
}
