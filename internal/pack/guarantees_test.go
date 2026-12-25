package pack_test

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/pack"
)

// The tests in this file state the guarantees of MergePacks for every
// protocol there is — found by reflection over config.ProtocolsConfig, so a
// protocol added later is covered (and exclusive) without anyone remembering
// to extend a list.

// protocolFields lists the fields of config.ProtocolsConfig with their yaml
// names.
func protocolFields() (names []string, index map[string]int) {
	t := reflect.TypeOf(config.ProtocolsConfig{})
	index = map[string]int{}
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ",")
		names = append(names, name)
		index[name] = i
	}
	return names, index
}

func isShared(proto string) bool {
	for _, p := range pack.SharedProtocols() {
		if p == proto {
			return true
		}
	}
	return false
}

// fillBlock builds an enabled block of the given protocol on port, with one
// entry in every list it has (at any depth), each identified by tag: ids
// "<tag>-<n>", names tag, and paths/methods/operations "/<tag>" so that the
// entries of different tags never claim the same surface.
func fillBlock(cfg *config.Config, proto string, port int, tag string) reflect.Value {
	_, index := protocolFields()
	pv := reflect.ValueOf(&cfg.Protocols).Elem().Field(index[proto])
	pv.Set(reflect.New(pv.Type().Elem()))
	block := pv.Elem()
	n := 0
	var fill func(v reflect.Value)
	fill = func(v reflect.Value) {
		for i := 0; i < v.NumField(); i++ {
			f, name := v.Field(i), v.Type().Field(i).Name
			switch {
			case f.Kind() == reflect.String && name == "ID":
				n++
				f.SetString(fmt.Sprintf("%s-%d", tag, n))
			case f.Kind() == reflect.String && (name == "Name" || name == "Username"):
				f.SetString(tag)
			case f.Kind() == reflect.String && (name == "Path" || name == "Method" || name == "OperationName"):
				f.SetString("/" + tag)
			case f.Kind() == reflect.Struct:
				fill(f)
			case f.Kind() == reflect.Slice && f.Type().Elem().Kind() == reflect.Struct && name != "Listeners":
				f.Set(reflect.MakeSlice(f.Type(), 1, 1))
				fill(f.Index(0))
			}
		}
	}
	fill(block)
	block.FieldByName("Enabled").SetBool(true)
	block.FieldByName("Port").SetInt(int64(port))
	if proto == "graphql" {
		block.FieldByName("Path").SetString("/graphql") // the endpoint, not a mock's path
	}
	return block
}

func snapshot(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// blockPack is a pack with a filled block of one protocol, allowed every
// capability (what a pack loses without them is tested on its own).
func blockPack(t *testing.T, name, proto string, port int, mod ...func(*pack.Spec)) pack.PackConfig {
	t.Helper()
	pc := packCfg(t, name, "", append([]func(*pack.Spec){func(s *pack.Spec) { s.Allow = pack.Capabilities }}, mod...)...)
	fillBlock(pc.Config, proto, port, name)
	return pc
}

// merge is mustMergeResult without validating the result: the filled blocks
// of these tests are shaped like configs, not valid ones.
func merge(t *testing.T, local *config.Config, packs ...pack.PackConfig) *pack.MergeResult {
	t.Helper()
	res, err := pack.MergePacks(local, packs)
	if err != nil {
		t.Fatalf("MergePacks: %v", err)
	}
	return res
}

// TestExclusiveServersNeverMixSources: for every protocol whose matching the
// merge does not model, a server has the entries of one source. Two sources
// on one port are refused; on its own port a pack runs its own server with
// its whole block, and the local config's block is not touched at all.
func TestExclusiveServersNeverMixSources(t *testing.T) {
	names, index := protocolFields()
	exclusive := 0
	for _, proto := range names {
		if isShared(proto) {
			continue
		}
		exclusive++
		t.Run(proto, func(t *testing.T) {
			block := func(cfg *config.Config) any {
				return reflect.ValueOf(&cfg.Protocols).Elem().Field(index[proto]).Interface()
			}
			newLocal := func() *config.Config {
				local := cfgYAML(t, "")
				fillBlock(local, proto, 7000, "local")
				return local
			}

			// Local + pack on one port; and pack + pack.
			wantMergeError(t, newLocal(), []pack.PackConfig{blockPack(t, "a", proto, 7000)},
				proto+" conflict on port 7000", "local config", "team/a:1.0.0", "one source only", "port_offset",
				"only supported for HTTP, WebSocket, gRPC, GraphQL and CoAP")
			wantMergeError(t, cfgYAML(t, ""), []pack.PackConfig{blockPack(t, "a", proto, 7000), blockPack(t, "b", proto, 6990, func(s *pack.Spec) { s.PortOffset = 10 })},
				proto+" conflict on port 7000", "team/a:1.0.0", "team/b:1.0.0")
			// A rejected merge leaves the local config as it was.
			local := newLocal()
			before := snapshot(t, local)
			if _, err := pack.MergePacks(local, []pack.PackConfig{blockPack(t, "a", proto, 7000)}); err == nil || snapshot(t, local) != before {
				t.Fatalf("err = %v; the local config changed: %v", err, snapshot(t, local) != before)
			}

			// With a port of its own, each pack runs its own server: the
			// local block is exactly what it was, and each pack's block is
			// served whole, from the pack alone.
			local = newLocal()
			before = snapshot(t, block(local))
			a := blockPack(t, "a", proto, 7000, func(s *pack.Spec) { s.PortOffset = 1 })
			b := blockPack(t, "b", proto, 7000, func(s *pack.Spec) { s.PortOffset = 2 })
			res := merge(t, local, a, b)
			if got := snapshot(t, block(local)); got != before {
				t.Fatalf("the local %s block changed:\n%s\nwas:\n%s", proto, got, before)
			}
			if len(local.PackServers) != 2 {
				t.Fatalf("pack servers = %+v, want one per pack", local.PackServers)
			}
			for i, pc := range []pack.PackConfig{a, b} {
				own := local.PackServers[i]
				if own.Source != "reg.example/team/"+string(rune('a'+i)) || own.Label != pc.Label {
					t.Fatalf("pack server %d = %q / %q", i, own.Source, own.Label)
				}
				ownBlock := reflect.ValueOf(&own.Protocols).Elem().Field(index[proto])
				if ownBlock.IsNil() || snapshot(t, ownBlock.Interface()) != snapshot(t, block(pc.Config)) || int(ownBlock.Elem().FieldByName("Port").Int()) != 7001+i {
					t.Fatalf("pack %s's own %s server is not its block on port %d: %s", pc.Label, proto, 7001+i, snapshot(t, ownBlock.Interface()))
				}
				if s := res.Packs[i].String(); !strings.Contains(s, fmt.Sprintf("own servers, with the pack's settings: %s on :%d", proto, 7001+i)) {
					t.Fatalf("summary = %q, want the pack's own server named", s)
				}
			}

			// The only source of the protocol: its block is the protocol's
			// server, settings and all.
			local = cfgYAML(t, "")
			only := blockPack(t, "a", proto, 7000)
			res = merge(t, local, only)
			if snapshot(t, block(local)) != snapshot(t, block(only.Config)) || len(local.PackServers) != 0 {
				t.Fatalf("the pack's %s block was not taken over whole: %s", proto, snapshot(t, block(local)))
			}
			if s := res.Packs[0].String(); !strings.Contains(s, "own servers, with the pack's settings: "+proto+" on :7000") {
				t.Fatalf("summary = %q", s)
			}
		})
	}
	if exclusive < 15 {
		t.Fatalf("only %d exclusive protocols found; the protocol list is not what this test expects", exclusive)
	}
}

// TestNoPackEntryReachesAnotherSourcesLists walks every list of every
// protocol block: when a pack is merged, the only list of the local block
// that may grow is the mock list of a shared protocol — and only by the
// pack's mocks, after the local ones. Users, exchanges, bindings, traps,
// v3 users, files, rules, mailboxes: never.
func TestNoPackEntryReachesAnotherSourcesLists(t *testing.T) {
	names, index := protocolFields()
	for _, proto := range names {
		t.Run(proto, func(t *testing.T) {
			local := cfgYAML(t, "")
			lb := fillBlock(local, proto, 7000, "local")
			lists := map[string]string{}
			for i := 0; i < lb.NumField(); i++ {
				if lb.Field(i).Kind() == reflect.Slice {
					lists[lb.Type().Field(i).Name] = snapshot(t, lb.Field(i).Interface())
				}
			}
			offset := 1 // exclusive: the pack needs a port of its own
			if isShared(proto) {
				offset = 0
			}
			merge(t, local, blockPack(t, "a", proto, 7000, func(s *pack.Spec) { s.PortOffset = offset }))

			lb = reflect.ValueOf(&local.Protocols).Elem().Field(index[proto]).Elem()
			for name, before := range lists {
				after := snapshot(t, lb.FieldByName(name).Interface())
				mockList := isShared(proto) && (name == "Mocks" || name == "Services")
				switch {
				case !mockList && after != before:
					t.Errorf("%s.%s of the local config changed in a merge:\n%s\nwas:\n%s", proto, name, after, before)
				case mockList:
					if lb.FieldByName(name).Len() != 2 || !strings.HasPrefix(after, strings.TrimSuffix(before, "]")) {
						t.Errorf("%s.%s = %s, want the local entry followed by the pack's", proto, name, after)
					}
					if !strings.Contains(after, `"source":"reg.example/team/a"`) {
						t.Errorf("%s.%s: the pack's mock does not carry its source: %s", proto, name, after)
					}
				}
			}
		})
	}
}

// TestSharedServerTakesNoPackSettings: on a shared server only a pack's
// mocks are merged. Every server-level setting — found by reflection — is
// set to something else in the pack; none may reach the server, and the
// warning must name each one.
func TestSharedServerTakesNoPackSettings(t *testing.T) {
	_, index := protocolFields()
	// scramble sets a non-default value in every settings field of block and
	// returns their yaml names.
	scramble := func(block reflect.Value) []string {
		var names []string
		for i := 0; i < block.NumField(); i++ {
			f, sf := block.Field(i), block.Type().Field(i)
			switch sf.Name {
			case "Enabled", "Port", "TLS", "Path", "OpenAPI", "AsyncAPI":
				continue
			}
			switch f.Kind() {
			case reflect.Slice:
				continue
			case reflect.Bool:
				f.SetBool(!f.Bool())
			case reflect.String:
				f.SetString("set-by-pack")
			case reflect.Int, reflect.Int64:
				f.SetInt(f.Int() + 4242)
			case reflect.Pointer:
				f.Set(reflect.New(f.Type().Elem()))
				if e := f.Elem().FieldByName("Enabled"); e.IsValid() {
					e.SetBool(true)
				}
			default:
				t.Fatalf("%s: no way to scramble a %s", sf.Name, f.Kind())
			}
			name, _, _ := strings.Cut(sf.Tag.Get("yaml"), ",")
			names = append(names, name)
		}
		return names
	}
	settings := func(block reflect.Value) string {
		out := map[string]any{}
		for i := 0; i < block.NumField(); i++ {
			if block.Field(i).Kind() != reflect.Slice {
				out[block.Type().Field(i).Name] = block.Field(i).Interface()
			}
		}
		return snapshot(t, out)
	}
	for _, proto := range pack.SharedProtocols() {
		t.Run(proto, func(t *testing.T) {
			// Shared with the local config.
			local := cfgYAML(t, "")
			lb := fillBlock(local, proto, 7000, "local")
			before := settings(lb)
			p := blockPack(t, "a", proto, 7000)
			changed := scramble(reflect.ValueOf(&p.Config.Protocols).Elem().Field(index[proto]).Elem())
			warnings := merge(t, local, p).Warnings
			if got := settings(reflect.ValueOf(&local.Protocols).Elem().Field(index[proto]).Elem()); got != before {
				t.Fatalf("a pack's settings reached the shared %s server:\n%s\nwas:\n%s", proto, got, before)
			}
			for _, name := range changed {
				if !hasWarning(warnings, "team/a:1.0.0", proto+" settings", name, "ignored") {
					t.Errorf("no warning names the ignored %s setting %q: %v", proto, name, warnings)
				}
			}
			if len(changed) == 0 && len(warnings) != 0 {
				t.Errorf("warnings = %v, want none", warnings)
			}

			// Declared by one pack, then shared by another: the first
			// pack's settings stop applying too, and it is told.
			local = cfgYAML(t, "")
			first := blockPack(t, "a", proto, 7000)
			changed = scramble(reflect.ValueOf(&first.Config.Protocols).Elem().Field(index[proto]).Elem())
			defaults := cfgYAML(t, "")
			db := fillBlock(defaults, proto, 7000, "x")
			config.ApplyDefaults(defaults)
			warnings = merge(t, local, first, blockPack(t, "b", proto, 7000)).Warnings
			if got := settings(reflect.ValueOf(&local.Protocols).Elem().Field(index[proto]).Elem()); got != settings(db) {
				t.Fatalf("a %s server shared by two packs kept the first pack's settings:\n%s\ndefaults:\n%s", proto, got, settings(db))
			}
			for _, name := range changed {
				if !hasWarning(warnings, "team/a:1.0.0", proto+" settings", name, "no longer apply", "team/b:1.0.0") {
					t.Errorf("no warning tells pack a that its %s setting %q no longer applies: %v", proto, name, warnings)
				}
			}

			// Alone, a pack's settings are its own.
			local = cfgYAML(t, "")
			alone := blockPack(t, "a", proto, 7000)
			scramble(reflect.ValueOf(&alone.Config.Protocols).Elem().Field(index[proto]).Elem())
			want := settings(reflect.ValueOf(&alone.Config.Protocols).Elem().Field(index[proto]).Elem())
			if w := merge(t, local, alone).Warnings; len(w) != 0 {
				t.Errorf("warnings = %v, want none", w)
			}
			if got := settings(reflect.ValueOf(&local.Protocols).Elem().Field(index[proto]).Elem()); got != want {
				t.Fatalf("a pack that is the only %s source lost its settings:\n%s\nwant:\n%s", proto, got, want)
			}
		})
	}
}

// TestEveryPackEntryCarriesItsSource: everything a pack contributes — in
// every protocol, at any depth — is marked with the pack, and nothing of
// the local config is.
func TestEveryPackEntryCarriesItsSource(t *testing.T) {
	names, _ := protocolFields()
	sources := func(v any) (local, packed int) {
		s := snapshot(t, v)
		return strings.Count(s, `"id":"local-`) - strings.Count(s, `"source":"`) + strings.Count(s, `"source":"reg.example/team/a"`),
			strings.Count(s, `"source":"reg.example/team/a"`)
	}
	for _, proto := range names {
		local := cfgYAML(t, "")
		fillBlock(local, proto, 7000, "local")
		p := blockPack(t, "a", proto, 7001)
		wantEntries := strings.Count(snapshot(t, p.Config.Protocols), `"id":"a-`)
		merge(t, local, p)
		all := map[string]any{"protocols": local.Protocols, "own": local.PackServers}
		if _, packed := sources(all); packed != wantEntries || wantEntries == 0 {
			t.Errorf("%s: %d of the pack's %d entries carry its source: %s", proto, packed, wantEntries, snapshot(t, all))
		}
		if s := snapshot(t, all); strings.Count(s, `"source":"`) != wantEntries {
			t.Errorf("%s: an entry that is not the pack's carries a source: %s", proto, s)
		}
	}
	// Scenarios too.
	local := cfgYAML(t, "scenarios:\n  - {id: s, name: n, description: d, patches: []}\n")
	mustMerge(t, local, packCfg(t, "a", "scenarios:\n  - {id: s, name: n, description: d, patches: []}\n"))
	if len(local.Scenarios) != 2 || local.Scenarios[0].Source != "" || local.Scenarios[1].Source != "reg.example/team/a" {
		t.Fatalf("scenarios = %+v", local.Scenarios)
	}
}

// TestMergeOrderIsLocalThenEachPackInItsOwnOrder is the regression test for
// an override reordering the winning pack's mocks: pack b's "shared" used to
// be put in the slot of pack a's "shared", ahead of b's own, more specific
// "b-me", which it then shadowed.
func TestMergeOrderIsLocalThenEachPackInItsOwnOrder(t *testing.T) {
	local := cfgYAML(t, httpCfg("8080", httpMock("l1", "/l/1", "l1"), httpMock("l2", "/l/*", "l2")))
	a := packCfg(t, "a", httpCfg("8080", httpMock("a1", "/a/1", "a1"), httpMock("shared", "/a/shared", "a"), httpMock("a2", "/a/2", "a2")))
	b := packCfg(t, "b", httpCfg("8080", httpMock("b-me", "/b/users/me", "b-me"), httpMock("shared", "/b/users/*", "b"), httpMock("b2", "/b/2", "b2")))
	warnings := mustMerge(t, local, a, b)

	var order []string
	for _, m := range local.Protocols.HTTP.Mocks {
		order = append(order, m.ID+"@"+m.Source)
	}
	want := []string{"l1@", "l2@", "a1@reg.example/team/a", "a2@reg.example/team/a", "b-me@reg.example/team/b", "shared@reg.example/team/b", "b2@reg.example/team/b"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v\nwant    %v", order, want)
	}
	res, ok := engine.HTTPMatch(local.Protocols.HTTP.Mocks, "GET", "/b/users/me", nil, nil, "", nil)
	if !ok || res.MockID != "b-me" {
		t.Fatalf("/b/users/me is answered by %q, want b-me (pack b's own order)", res.MockID)
	}
	if len(warnings) != 1 || !hasWarning(warnings, `http mock "shared" from reg.example/team/b:1.0.0 overrides the one from reg.example/team/a:1.0.0`) {
		t.Fatalf("warnings = %v", warnings)
	}
}

// TestMergeNeverChangesWhatASourceAnswers is the property behind the order
// rule: for a source that keeps all of its mocks — the local config, or the
// last-declared pack — merging it with other packs never changes which of
// its mocks answers a request, whatever ids those packs share with it. And
// no request it does not answer is answered in its name.
func TestMergeNeverChangesWhatASourceAnswers(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	segs := []string{"a", "b", "c"}
	pattern := func() string {
		n := 1 + rng.Intn(3)
		parts := make([]string, n)
		for i := range parts {
			switch r := rng.Intn(10); {
			case r < 6:
				parts[i] = segs[rng.Intn(len(segs))]
			case r < 8:
				parts[i] = fmt.Sprintf("{p%d}", i)
			case i == n-1:
				parts[i] = "*"
			default:
				parts[i] = segs[rng.Intn(len(segs))]
			}
		}
		return "/" + strings.Join(parts, "/")
	}
	mocks := func(prefix string, ids []string) string {
		var out []string
		for _, id := range ids {
			method := []string{"GET", "POST"}[rng.Intn(2)]
			out = append(out, "      - id: "+id+"\n        request: {method: "+method+", path: \""+prefix+pattern()+"\"}\n        response: {status: 200}\n")
		}
		return httpCfg("8080", out...)
	}
	var requests []string
	for _, root := range []string{"/src", "/p1", "/p2", ""} {
		for _, x := range segs {
			requests = append(requests, root+"/"+x)
			for _, y := range segs {
				requests = append(requests, root+"/"+x+"/"+y, root+"/"+x+"/"+y+"/"+segs[rng.Intn(3)])
			}
		}
	}
	answer := func(list []config.HTTPMock, method, path string) string {
		res, ok := engine.HTTPMatch(list, method, path, nil, nil, "", nil)
		if !ok {
			return "-"
		}
		return res.MockID + "@" + res.Source
	}

	configs, checked := 0, 0
	for round := 0; round < 300; round++ {
		ids := []string{"m1", "m2", "m3", "m4", "m5", "m6"}[:2+rng.Intn(5)]
		srcYAML := mocks("/src", ids)
		// The other packs live under their own roots; they reuse some of
		// the source's ids, which the source wins.
		otherIDs := func(tag string) []string {
			out := []string{tag + "-x", tag + "-y"}
			for _, id := range ids {
				if rng.Intn(3) == 0 {
					out = append(out, id)
				}
			}
			rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
			return out
		}
		p1, p2 := packCfg(t, "p1", mocks("/p1", otherIDs("p1"))), packCfg(t, "p2", mocks("/p2", otherIDs("p2")))

		for _, srcIsLocal := range []bool{true, false} {
			alone := cfgYAML(t, srcYAML).Protocols.HTTP.Mocks
			merged, wantSource := cfgYAML(t, srcYAML), ""
			packs := []pack.PackConfig{p1, p2}
			if !srcIsLocal {
				merged, wantSource = cfgYAML(t, ""), "reg.example/team/src"
				packs = append(packs, packCfg(t, "src", srcYAML)) // declared last: it wins its ids
			}
			// The packs are merged in place: use fresh copies.
			fresh := make([]pack.PackConfig, len(packs))
			for i, pc := range packs {
				fresh[i] = pc
				cp := *pc.Config
				h := *pc.Config.Protocols.HTTP
				h.Mocks = append([]config.HTTPMock(nil), h.Mocks...)
				cp.Protocols.HTTP = &h
				fresh[i].Config = &cp
			}
			if _, err := pack.MergePacks(merged, fresh); err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
			configs++
			for _, method := range []string{"GET", "POST"} {
				for _, path := range requests {
					checked++
					want := answer(alone, method, path)
					got := answer(merged.Protocols.HTTP.Mocks, method, path)
					if want != "-" {
						want = strings.TrimSuffix(want, "@") + "@" + wantSource
					}
					fromSource := strings.HasSuffix(got, "@"+wantSource) && got != "-"
					if (want != "-" && got != want) || (want == "-" && fromSource) {
						t.Fatalf("round %d (source is local: %v): %s %s is answered by %s after the merge, by %s on its own\nsource: %s", round, srcIsLocal, method, path, got, want, srcYAML)
					}
				}
			}
		}
	}
	t.Logf("%d merged configs, %d requests compared", configs, checked)
}
