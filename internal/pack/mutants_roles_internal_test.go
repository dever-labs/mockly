package pack

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// The tests in this file run the role decision of the merge (merger.prepare:
// primary, shared, own server, or nothing) over EVERY protocol of
// config.ProtocolsConfig by reflection, so that a protocol added later is
// held to the same rules without anybody writing a test for it.

func testPack(t *testing.T, name string) PackConfig {
	t.Helper()
	ref, err := ParseReference("reg.example/team/" + name + ":1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	return PackConfig{Spec: Spec{Ref: ref}, Label: ref.RepositoryRef() + ":1.0.0", Config: &config.Config{}}
}

// setSurface gives an entry of a shared protocol the surface s, so that
// entries of different sources do not overlap.
func setSurface(item reflect.Value, s string) {
	switch m := item.Addr().Interface().(type) {
	case *config.HTTPMock:
		m.Request.Path = "/" + s
	case *config.WebSocketMock:
		m.Path = "/" + s
	case *config.CoAPMock:
		m.Path = "/" + s
	case *config.GRPCMock:
		m.Method = "/svc.Svc/" + s
	case *config.GraphQLMock:
		m.OperationName = s
	}
}

// protoBlock sets protocol field f of cfg to an enabled block on port, with
// one entry per id in its first list of entries (each with a surface of its
// own), and returns the block.
func protoBlock(cfg *config.Config, f, port int, ids ...string) reflect.Value {
	pv := reflect.ValueOf(&cfg.Protocols).Elem().Field(f)
	pv.Set(reflect.New(pv.Type().Elem()))
	pv.Elem().FieldByName("Enabled").SetBool(true)
	pv.Elem().FieldByName("Port").SetInt(int64(port))
	if len(ids) > 0 {
		l := idListsOf(pv.Type().Elem(), nil, "")[0]
		l.fill(pv.Elem(), ids...)
		list := pv.Elem()
		for _, j := range l.fields[:len(l.fields)-1] {
			list = list.Field(j).Index(0)
		}
		list = list.Field(l.fields[len(l.fields)-1])
		for k := 0; k < list.Len(); k++ {
			setSurface(list.Index(k), ids[k])
		}
	}
	return pv.Elem()
}

// sourcesOf returns the Source of every entry (a struct with an ID) of a
// protocol block, as "id=source".
func sourcesOf(block reflect.Value) []string {
	var out []string
	visitValues(block, func(v reflect.Value) {
		if v.Kind() != reflect.Struct {
			return
		}
		id, src := v.FieldByName("ID"), v.FieldByName("Source")
		if id.IsValid() && src.IsValid() && id.Kind() == reflect.String {
			out = append(out, id.String()+"="+src.String())
		}
	})
	return out
}

func eachProtocol(t *testing.T, fn func(t *testing.T, f int, proto string, shared bool)) {
	pt := reflect.TypeOf(config.ProtocolsConfig{})
	for f := 0; f < pt.NumField(); f++ {
		proto := yamlName(pt.Field(f).Tag.Get("yaml"))
		t.Run(proto, func(t *testing.T) { fn(t, f, proto, sharedProtocols[proto]) })
	}
}

func TestSharedProtocolsAreTheFiveModelled(t *testing.T) {
	if got := strings.Join(SharedProtocols(), ","); got != "coap,graphql,grpc,http,websocket" {
		t.Fatalf("SharedProtocols() = %s: a protocol may only be shared when checkSurfaces models its request surface (claims) — and then this test, the surface tests and the docs need it too", got)
	}
}

// A protocol the local config does not declare is served from the pack: the
// pack's block becomes the protocol's server, with every entry of the pack,
// once, marked with its source.
func TestRolePrimary(t *testing.T) {
	eachProtocol(t, func(t *testing.T, f int, proto string, shared bool) {
		local := &config.Config{}
		a := testPack(t, "a")
		protoBlock(a.Config, f, 7001, "a1", "a2")
		res, err := MergePacks(local, []PackConfig{a})
		if err != nil {
			t.Fatal(err)
		}
		lv := reflect.ValueOf(&local.Protocols).Elem().Field(f)
		if lv.IsNil() || !lv.Elem().FieldByName("Enabled").Bool() || lv.Elem().FieldByName("Port").Int() != 7001 {
			t.Fatalf("the pack's %s server is not in the merged config", proto)
		}
		want := []string{"a1=" + a.Source(), "a2=" + a.Source()}
		if got := sourcesOf(lv.Elem()); !reflect.DeepEqual(got, want) {
			t.Errorf("entries = %v, want %v (each once, marked with the pack as its source)", got, want)
		}
		if len(local.PackServers) != 0 {
			t.Errorf("PackServers = %+v, want none: the pack's block is the protocol's server", local.PackServers)
		}
		sum := res.Packs[0]
		if sum.Mocks[proto] != 2 || len(sum.Mocks) != 1 || sum.Overridden != 0 {
			t.Errorf("summary mocks = %v, overridden %d; want 2 %s", sum.Mocks, sum.Overridden, proto)
		}
		// A server that is the pack's alone is listed; a shared protocol's
		// server is not the pack's alone (others may join it).
		wantServers := []string{fmt.Sprintf("%s on :7001", proto)}
		if shared {
			wantServers = nil
		}
		if !reflect.DeepEqual(sum.Servers, wantServers) {
			t.Errorf("summary servers = %q, want %q", sum.Servers, wantServers)
		}
		if len(res.Warnings) != 0 {
			t.Errorf("warnings = %q", res.Warnings)
		}
	})
}

// Two packs on one port, where the local config does not declare the
// protocol: the five shared protocols serve both; every other protocol
// refuses, naming the two packs (not the local config).
func TestRoleSecondPackOnAPacksServer(t *testing.T) {
	eachProtocol(t, func(t *testing.T, f int, proto string, shared bool) {
		local := &config.Config{}
		a, b := testPack(t, "a"), testPack(t, "b")
		protoBlock(a.Config, f, 7001, "a1")
		protoBlock(b.Config, f, 7001, "b1", "b2")
		res, err := MergePacks(local, []PackConfig{a, b})
		if !shared {
			want := exclusiveError(proto, 7001, a.Label, b.Label)
			if err == nil || err.Error() != want.Error() {
				t.Fatalf("err = %v\nwant %v", err, want)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		lv := reflect.ValueOf(&local.Protocols).Elem().Field(f)
		want := []string{"a1=" + a.Source(), "b1=" + b.Source(), "b2=" + b.Source()}
		if got := sourcesOf(lv.Elem()); !reflect.DeepEqual(got, want) {
			t.Errorf("entries = %v, want %v", got, want)
		}
		if res.Packs[0].Mocks[proto] != 1 || res.Packs[1].Mocks[proto] != 2 {
			t.Errorf("summary mocks = %v and %v", res.Packs[0].Mocks, res.Packs[1].Mocks)
		}
		if len(res.Packs[0].Servers)+len(res.Packs[1].Servers) != 0 || len(local.PackServers) != 0 {
			t.Errorf("a shared server was reported as a pack's own: %q %q %+v", res.Packs[0].Servers, res.Packs[1].Servers, local.PackServers)
		}
	})
}

// A protocol the local config declares on the same port: shared for the five
// modelled protocols (the pack's entries after the local ones), an error for
// every other — and the error leaves the local server untouched.
func TestRoleSamePortAsLocal(t *testing.T) {
	eachProtocol(t, func(t *testing.T, f int, proto string, shared bool) {
		local := &config.Config{}
		protoBlock(local, f, 7001, "l1")
		a := testPack(t, "a")
		protoBlock(a.Config, f, 7001, "a1", "a2")
		res, err := MergePacks(local, []PackConfig{a})
		lv := reflect.ValueOf(&local.Protocols).Elem().Field(f)
		if !shared {
			want := exclusiveError(proto, 7001, originLocal, a.Label)
			if err == nil || err.Error() != want.Error() {
				t.Fatalf("err = %v\nwant %v", err, want)
			}
			if got := sourcesOf(lv.Elem()); !reflect.DeepEqual(got, []string{"l1="}) {
				t.Errorf("after the error the local entries are %v", got)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"l1=", "a1=" + a.Source(), "a2=" + a.Source()}
		if got := sourcesOf(lv.Elem()); !reflect.DeepEqual(got, want) {
			t.Errorf("entries = %v, want %v", got, want)
		}
		if sum := res.Packs[0]; sum.Mocks[proto] != 2 || len(sum.Servers) != 0 || len(local.PackServers) != 0 {
			t.Errorf("summary = %+v, pack servers %+v", sum, local.PackServers)
		}
		if len(res.Warnings) != 0 {
			t.Errorf("warnings = %q", res.Warnings)
		}
	})
}

// A protocol the local config declares on another port: the pack's block
// runs as a server of the pack's own (HTTP: as a listener of the HTTP
// server), and nothing of it is added to the local server.
func TestRoleOwnServer(t *testing.T) {
	eachProtocol(t, func(t *testing.T, f int, proto string, shared bool) {
		local := &config.Config{}
		protoBlock(local, f, 7001, "l1")
		a := testPack(t, "a")
		block := protoBlock(a.Config, f, 7002, "a1", "a2")
		res, err := MergePacks(local, []PackConfig{a})
		if err != nil {
			t.Fatal(err)
		}
		lv := reflect.ValueOf(&local.Protocols).Elem().Field(f)
		sum := res.Packs[0]
		if proto == "http" {
			h := local.Protocols.HTTP
			if len(h.Listeners) != 1 || h.Listeners[0].Port != 7002 || h.Listeners[0].Name != "pack-a" || h.Port != 7001 {
				t.Fatalf("listeners = %+v on default port %d", h.Listeners, h.Port)
			}
			if len(h.Mocks) != 3 || h.Mocks[0].Listener != "" || h.Mocks[1].Listener != "pack-a" || h.Mocks[2].Listener != "pack-a" {
				t.Fatalf("mocks = %+v", h.Mocks)
			}
			if len(local.PackServers) != 0 || len(sum.Servers) != 0 || sum.Mocks["http"] != 2 {
				t.Errorf("pack servers %+v, summary %+v", local.PackServers, sum)
			}
			return
		}
		if got := sourcesOf(lv.Elem()); !reflect.DeepEqual(got, []string{"l1="}) || lv.Elem().FieldByName("Port").Int() != 7001 {
			t.Errorf("the local %s server changed: entries %v", proto, got)
		}
		if len(local.PackServers) != 1 {
			t.Fatalf("PackServers = %+v, want the pack's own %s server", local.PackServers, proto)
		}
		srv := local.PackServers[0]
		if srv.Source != a.Source() || srv.Label != a.Label {
			t.Errorf("pack server source/label = %q/%q", srv.Source, srv.Label)
		}
		sv := reflect.ValueOf(&srv.Protocols).Elem()
		for g := 0; g < sv.NumField(); g++ {
			if (g == f) == sv.Field(g).IsNil() {
				t.Errorf("pack server: protocol field %d set=%v, want only %s", g, !sv.Field(g).IsNil(), proto)
			}
		}
		if sv.Field(f).IsNil() {
			return
		}
		if sv.Field(f).Pointer() != block.Addr().Pointer() {
			t.Error("the pack's own server is not the pack's whole block")
		}
		want := []string{"a1=" + a.Source(), "a2=" + a.Source()}
		if got := sourcesOf(sv.Field(f).Elem()); !reflect.DeepEqual(got, want) {
			t.Errorf("own server entries = %v, want %v", got, want)
		}
		if sum.Mocks[proto] != 2 || !reflect.DeepEqual(sum.Servers, []string{fmt.Sprintf("%s on :7002", proto)}) {
			t.Errorf("summary = %+v", sum)
		}
		if len(res.Warnings) != 0 {
			t.Errorf("warnings = %q", res.Warnings)
		}
	})
}

// Two packs that would each run a server of their own on one port: never
// shared, whatever the protocol (HTTP has no own servers: one listener).
func TestRoleTwoOwnServersOnOnePort(t *testing.T) {
	eachProtocol(t, func(t *testing.T, f int, proto string, shared bool) {
		local := &config.Config{}
		protoBlock(local, f, 7001, "l1")
		a, b := testPack(t, "a"), testPack(t, "b")
		protoBlock(a.Config, f, 7002, "a1")
		protoBlock(b.Config, f, 7002, "b1")
		_, err := MergePacks(local, []PackConfig{a, b})
		switch {
		case proto == "http":
			if err != nil {
				t.Fatal(err)
			}
			h := local.Protocols.HTTP
			if len(h.Listeners) != 1 || len(h.Mocks) != 3 || h.Mocks[1].Listener != "pack-a" || h.Mocks[2].Listener != "pack-a" {
				t.Fatalf("listeners %+v, mocks %+v: want both packs on the one listener of port 7002", h.Listeners, h.Mocks)
			}
		case shared:
			want := fmt.Sprintf("pack: %s conflict on port 7002: %s and %s both run a %s server of their own there, and a pack's own server is not shared with another source.", proto, a.Label, b.Label, proto)
			if err == nil || !strings.HasPrefix(err.Error(), want) || !strings.Contains(err.Error(), "port_offset") {
				t.Fatalf("err = %v\nwant %s ...", err, want)
			}
		default:
			want := exclusiveError(proto, 7002, a.Label, b.Label)
			if err == nil || err.Error() != want.Error() {
				t.Fatalf("err = %v\nwant %v", err, want)
			}
		}
	})
}

// A protocol the local config declares but disables stays disabled: nothing
// of any pack is served or checked there, and the local block is untouched.
// (Two packs that would conflict with each other are no conflict there.)
func TestRoleNoneWhenLocalDisables(t *testing.T) {
	eachProtocol(t, func(t *testing.T, f int, proto string, shared bool) {
		local := &config.Config{}
		lblock := protoBlock(local, f, 7001, "same")
		lblock.FieldByName("Enabled").SetBool(false)
		a, b := testPack(t, "a"), testPack(t, "b")
		for _, p := range []PackConfig{a, b} {
			// Same id as the local entry, another id on the same surface, and
			// the same port: all of it would be an override or a conflict.
			protoBlock(p.Config, f, 7001, "same", "x")
			p.Config.Scenarios = []config.Scenario{{ID: "s", Patches: []config.MockPatch{{MockID: "x"}}}}
		}
		// A second port too: no own server either.
		protoBlock(b.Config, f, 7002, "same", "x")
		res, err := MergePacks(local, []PackConfig{a, b})
		if err != nil {
			t.Fatalf("a protocol the local config disables took part in a check: %v", err)
		}
		lv := reflect.ValueOf(&local.Protocols).Elem().Field(f)
		if lv.Elem().FieldByName("Enabled").Bool() || lv.Elem().FieldByName("Port").Int() != 7001 {
			t.Error("the disabled protocol was enabled or moved")
		}
		if got := sourcesOf(lv.Elem()); !reflect.DeepEqual(got, []string{"same="}) {
			t.Errorf("entries of the disabled protocol = %v, want the local one only", got)
		}
		if h := local.Protocols.HTTP; h != nil && len(h.Listeners) != 0 {
			t.Errorf("listeners = %+v", h.Listeners)
		}
		if len(local.PackServers) != 0 {
			t.Errorf("PackServers = %+v", local.PackServers)
		}
		var want []string
		for i, p := range []PackConfig{a, b} {
			if sum := res.Packs[i]; len(sum.Mocks) != 0 || sum.Overridden != 0 || len(sum.Servers) != 0 {
				t.Errorf("summary of %s = %+v, want nothing served", p.Label, sum)
			}
			if !strings.Contains(res.Packs[i].String(), "no mocks served") {
				t.Errorf("summary line = %q", res.Packs[i].String())
			}
			want = append(want, fmt.Sprintf("%s: the local config disables %s, so the pack's %s mocks are not served", p.Label, proto, proto))
		}
		// … and the scenario patches for them are dropped, with a warning.
		for _, p := range []PackConfig{a, b} {
			want = append(want, fmt.Sprintf("%s: scenario %q no longer patches mock %q, because that mock is not served from the pack (another source overrides the id, or its protocol is disabled)", p.Label, "s", "x"))
		}
		if !reflect.DeepEqual(res.Warnings, want) {
			t.Errorf("warnings:\n  %s\nwant:\n  %s", strings.Join(res.Warnings, "\n  "), strings.Join(want, "\n  "))
		}
		if len(local.Scenarios) != 2 || len(local.Scenarios[0].Patches) != 0 || len(local.Scenarios[1].Patches) != 0 {
			t.Errorf("scenarios = %+v, want both packs' scenarios without the patch", local.Scenarios)
		}
	})
}

// A protocol a pack declares but does not enable takes no part at all.
func TestRoleNoneWhenPackDisables(t *testing.T) {
	eachProtocol(t, func(t *testing.T, f int, proto string, shared bool) {
		for _, localHasIt := range []bool{false, true} {
			local := &config.Config{}
			if localHasIt {
				protoBlock(local, f, 7001, "same")
			}
			a := testPack(t, "a")
			protoBlock(a.Config, f, 7001, "same", "x").FieldByName("Enabled").SetBool(false)
			a.Spec.PortOffset = 10
			res, err := MergePacks(local, []PackConfig{a})
			if err != nil {
				t.Fatal(err)
			}
			lv := reflect.ValueOf(&local.Protocols).Elem().Field(f)
			if lv.IsNil() != !localHasIt {
				t.Fatalf("local has %s: %v, after the merge: %v", proto, localHasIt, !lv.IsNil())
			}
			if localHasIt {
				if got := sourcesOf(lv.Elem()); !reflect.DeepEqual(got, []string{"same="}) {
					t.Errorf("entries = %v", got)
				}
			}
			if sum := res.Packs[0]; len(sum.Mocks) != 0 || len(sum.Servers) != 0 || len(local.PackServers) != 0 || len(res.Warnings) != 0 {
				t.Errorf("summary = %+v, warnings %q", sum, res.Warnings)
			}
			// Not remapped either: it binds nothing.
			if got := reflect.ValueOf(&a.Config.Protocols).Elem().Field(f).Elem().FieldByName("Port").Int(); got != 7001 {
				t.Errorf("port_offset moved a disabled protocol to %d", got)
			}
		}
	})
}

// A pack that runs several protocols on ports of their own gets ONE pack
// server holding all of them.
func TestRoleOwnServerHoldsEveryOwnProtocol(t *testing.T) {
	pt := reflect.TypeOf(config.ProtocolsConfig{})
	local := &config.Config{}
	a := testPack(t, "a")
	n := 0
	for f := 0; f < pt.NumField(); f++ {
		if yamlName(pt.Field(f).Tag.Get("yaml")) == "http" {
			continue
		}
		protoBlock(local, f, 7000+f, "l")
		protoBlock(a.Config, f, 8000+f, "a")
		n++
	}
	res, err := MergePacks(local, []PackConfig{a})
	if err != nil {
		t.Fatal(err)
	}
	if len(local.PackServers) != 1 {
		t.Fatalf("%d pack servers, want 1", len(local.PackServers))
	}
	sv := reflect.ValueOf(&local.PackServers[0].Protocols).Elem()
	got := 0
	for f := 0; f < sv.NumField(); f++ {
		if !sv.Field(f).IsNil() {
			got++
		}
	}
	if got != n || len(res.Packs[0].Servers) != n {
		t.Errorf("the pack server holds %d protocols (summary: %d), want %d", got, len(res.Packs[0].Servers), n)
	}
}

// --- stampSource / restrict, over everything a config can hold ---------------

// populate fills v with non-zero values: every pointer set, every slice with
// two elements, every string "s".
func populate(v reflect.Value, depth int) {
	if depth > 12 {
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		populate(v.Elem(), depth+1)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 2, 2))
		for i := 0; i < 2; i++ {
			populate(v.Index(i), depth+1)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				populate(v.Field(i), depth+1)
			}
		}
	case reflect.String:
		v.SetString("s")
	case reflect.Bool:
		v.SetBool(true)
	}
}

// walkAll visits every value reachable from v through pointers, slices,
// arrays, maps and structs — independently of visitValues.
func walkAll(v reflect.Value, path string, fn func(path string, v reflect.Value)) {
	fn(path, v)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			walkAll(v.Elem(), path, fn)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < v.Len(); i++ {
			walkAll(v.Index(i), fmt.Sprintf("%s[%d]", path, i), fn)
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			walkAll(v.MapIndex(k), fmt.Sprintf("%s[%v]", path, k), fn)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				walkAll(v.Field(i), path+"."+v.Type().Field(i).Name, fn)
			}
		}
	}
}

// TestStampSourceReachesEverySourceField: every Source a config can hold —
// on mocks, rules, files, traps, webhooks, scenarios, at any depth — is set.
func TestStampSourceReachesEverySourceField(t *testing.T) {
	cfg := &config.Config{}
	populate(reflect.ValueOf(&cfg.Protocols).Elem(), 0)
	populate(reflect.ValueOf(&cfg.Scenarios).Elem(), 0)
	stampSource(reflect.ValueOf(cfg).Elem(), "reg.example/team/p")

	n := 0
	walkAll(reflect.ValueOf(cfg).Elem(), "config", func(path string, v reflect.Value) {
		if v.Kind() != reflect.Struct {
			return
		}
		if src := v.FieldByName("Source"); src.IsValid() && src.Kind() == reflect.String {
			n++
			if src.String() != "reg.example/team/p" {
				t.Errorf("%s.Source = %q: not stamped", path, src.String())
			}
		}
	})
	// 20 protocols with two entries each, at the very least.
	if n < 40 {
		t.Fatalf("only %d Source fields found: the walk is broken", n)
	}
	// Nothing else was touched.
	walkAll(reflect.ValueOf(cfg).Elem(), "config", func(path string, v reflect.Value) {
		if v.Kind() == reflect.String && !strings.HasSuffix(path, ".Source") && v.String() != "s" {
			t.Errorf("%s = %q: stampSource changed a field that is not a Source", path, v.String())
		}
	})
}

// TestRestrictRemovesEveryWebhookList: webhooks are found by type, wherever
// a protocol's entries carry them, and removed (or confined) all the same.
func TestRestrictRemovesEveryWebhookList(t *testing.T) {
	hookType := reflect.TypeOf([]config.Webhook{})
	count := func(cfg *config.Config) (lists, hooks, confined, sourced int) {
		walkAll(reflect.ValueOf(&cfg.Protocols).Elem(), "protocols", func(_ string, v reflect.Value) {
			if v.Type() != hookType {
				return
			}
			if v.Len() > 0 {
				lists++
			}
			for i := 0; i < v.Len(); i++ {
				hooks++
				wh := v.Index(i).Interface().(config.Webhook)
				if wh.PublicOnly {
					confined++
				}
				if wh.Source == "reg.example/team/p" {
					sourced++
				}
			}
		})
		return
	}
	for _, tc := range []struct {
		allow                     []Capability
		keep, confined            bool
		wantDisabled, wantGranted string
	}{
		{nil, false, false, "%d webhooks disabled (allow with allow: [webhooks])", ""},
		{[]Capability{CapLocalNetwork, CapGlobalFaults, CapSNMPTraps}, false, false, "%d webhooks disabled (allow with allow: [webhooks])", ""},
		{[]Capability{CapWebhooks}, true, true, "", "%d webhooks allowed, to public addresses only"},
		{[]Capability{CapWebhooks, CapLocalNetwork}, true, false, "", "%d webhooks allowed, to any address"},
	} {
		p := testPack(t, "p")
		p.Spec.Allow = tc.allow
		populate(reflect.ValueOf(&p.Config.Protocols).Elem(), 0)
		p.Config.Protocols.SNMP.Traps = nil
		_, before, _, _ := count(p.Config)
		if before < 4 {
			t.Fatalf("only %d webhooks in a fully populated config: the walk is broken", before)
		}
		for i := range p.Config.Protocols.HTTP.Mocks {
			for j := range p.Config.Protocols.HTTP.Mocks[i].Webhooks {
				p.Config.Protocols.HTTP.Mocks[i].Webhooks[j].PublicOnly = false
			}
		}
		m := &merger{summary: map[string]*PackSummary{p.Label: {}}}
		m.restrict(p)
		lists, hooks, confined, sourced := count(p.Config)
		sum := m.summary[p.Label]
		if !tc.keep {
			if lists != 0 || hooks != 0 {
				t.Errorf("allow %v: %d webhooks left in %d lists", tc.allow, hooks, lists)
			}
			want := fmt.Sprintf(tc.wantDisabled, before)
			if !reflect.DeepEqual(sum.Disabled, []string{want}) || len(sum.Granted) != 0 {
				t.Errorf("allow %v: disabled %q granted %q, want disabled %q", tc.allow, sum.Disabled, sum.Granted, want)
			}
			if !reflect.DeepEqual(m.warnings, []string{p.Label + ": " + want}) {
				t.Errorf("allow %v: warnings = %q", tc.allow, m.warnings)
			}
			continue
		}
		if hooks != before || sourced != before {
			t.Errorf("allow %v: %d of %d webhooks kept, %d marked with the pack as source", tc.allow, hooks, before, sourced)
		}
		if wantConfined := map[bool]int{true: before, false: 0}[tc.confined]; confined != wantConfined {
			t.Errorf("allow %v: %d of %d webhooks confined to public addresses, want %d", tc.allow, confined, before, wantConfined)
		}
		want := fmt.Sprintf(tc.wantGranted, before)
		if !reflect.DeepEqual(sum.Granted, []string{want}) || len(sum.Disabled) != 0 || len(m.warnings) != 0 {
			t.Errorf("allow %v: granted %q disabled %q warnings %q, want granted %q", tc.allow, sum.Granted, sum.Disabled, m.warnings, want)
		}
	}
}

// TestRestrictReachesWhatVisitValuesReaches guards the walk restrict and
// stampSource rely on: visitValues does not look inside maps, so a config
// type that puts webhooks or a Source behind a map would escape both.
func TestRestrictReachesWhatVisitValuesReaches(t *testing.T) {
	hookType := reflect.TypeOf([]config.Webhook{})
	seen := map[reflect.Type]bool{}
	var walk func(t reflect.Type, path string, viaMap bool)
	walk = func(typ reflect.Type, path string, viaMap bool) {
		if viaMap && typ == hookType {
			t.Errorf("%s: webhooks behind a map are not found by merger.restrict (visitValues does not walk maps)", path)
		}
		switch typ.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walk(typ.Elem(), path, viaMap)
		case reflect.Map:
			walk(typ.Elem(), path+"[]", true)
		case reflect.Struct:
			if seen[typ] && !viaMap {
				return
			}
			seen[typ] = true
			for i := 0; i < typ.NumField(); i++ {
				f := typ.Field(i)
				if viaMap && f.Name == "Source" && f.Type.Kind() == reflect.String {
					t.Errorf("%s.Source is behind a map: stampSource does not reach it (visitValues does not walk maps)", path)
				}
				if f.IsExported() {
					walk(f.Type, path+"."+f.Name, viaMap)
				}
			}
		}
	}
	walk(reflect.TypeOf(config.ProtocolsConfig{}), "protocols", false)
	walk(reflect.TypeOf(config.Scenario{}), "scenario", false)
}

// TestOnlySharedServersAreCheckedForOverlaps: a pack's mocks claim a surface
// only where they are served next to another source's — not on a server of
// the pack's own, and not for a protocol the local config disables. The
// entries here have no id (which MergePacks does not rely on), so nothing
// but the surface could keep them apart.
func TestOnlySharedServersAreCheckedForOverlaps(t *testing.T) {
	eachProtocol(t, func(t *testing.T, f int, proto string, shared bool) {
		if !shared {
			return
		}
		anon := func(cfg *config.Config, port int) reflect.Value {
			block := protoBlock(cfg, f, port, "x")
			visitValues(block, func(v reflect.Value) {
				if v.Kind() == reflect.Struct && v.FieldByName("ID").IsValid() && v.FieldByName("ID").Kind() == reflect.String {
					v.FieldByName("ID").SetString("")
				}
			})
			return block
		}
		// The control: on one server, the same surface is a conflict.
		local := &config.Config{}
		anon(local, 7001)
		a := testPack(t, "a")
		anon(a.Config, 7001)
		if _, err := MergePacks(local, []PackConfig{a}); err == nil || !strings.Contains(err.Error(), proto+" conflict on port 7001") {
			t.Fatalf("control: err = %v, want a %s conflict", err, proto)
		}

		// The local config disables the protocol: two packs on the same
		// surface serve nothing, and conflict over nothing.
		local = &config.Config{}
		anon(local, 7001).FieldByName("Enabled").SetBool(false)
		a, b := testPack(t, "a"), testPack(t, "b")
		anon(a.Config, 7001)
		anon(b.Config, 7001)
		if _, err := MergePacks(local, []PackConfig{a, b}); err != nil {
			t.Errorf("the local config disables %s, and its packs were checked against each other: %v", proto, err)
		}

		// A server of the pack's own: the same surface as the local
		// server's is on another port. (HTTP: a listener of its own.)
		local = &config.Config{}
		anon(local, 7001)
		a = testPack(t, "a")
		anon(a.Config, 7002)
		if _, err := MergePacks(local, []PackConfig{a}); err != nil {
			t.Errorf("a pack on a port of its own was checked against the local %s server: %v", proto, err)
		}
		// Two packs, each on its own port, next to a local server.
		local = &config.Config{}
		anon(local, 7001)
		a, b = testPack(t, "a"), testPack(t, "b")
		anon(a.Config, 7002)
		anon(b.Config, 7003)
		if _, err := MergePacks(local, []PackConfig{a, b}); err != nil {
			t.Errorf("two packs on ports of their own were checked against each other: %v", err)
		}
	})
}
