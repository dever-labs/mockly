package pack_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

// The tests in this file pin single decisions of the pack merge — each one
// exists because a one-line mutation of the code it covers passed the suite.
// They build configs as structs: MergePacks is given exactly what is written
// here, nothing a loader added.

func src(name string) string { return "reg.example/team/" + name }
func lbl(name string) string { return src(name) + ":1.0.0" }

// sPack is a pack with the given config.
func sPack(t *testing.T, name string, cfg *config.Config, mod ...func(*pack.Spec)) pack.PackConfig {
	t.Helper()
	spec := pack.Spec{Ref: mustRef(t, lbl(name))}
	for _, m := range mod {
		m(&spec)
	}
	return pack.PackConfig{Spec: spec, Label: lbl(name), Config: cfg}
}

func allow(caps ...pack.Capability) func(*pack.Spec) {
	return func(s *pack.Spec) { s.Allow = caps }
}

func hm(id, method, path string) config.HTTPMock {
	return config.HTTPMock{ID: id, Request: config.HTTPRequest{Method: method, Path: path}, Response: config.HTTPResponse{Status: 200}}
}

func httpOnly(port int, mocks ...config.HTTPMock) *config.Config {
	return &config.Config{Protocols: config.ProtocolsConfig{HTTP: &config.HTTPConfig{Enabled: true, Port: port, Mocks: mocks}}}
}

// served lists the HTTP mocks of a merged config as "id@source" ("id@" for
// the local config's), in serving order.
func served(cfg *config.Config) []string {
	var out []string
	for _, m := range cfg.Protocols.HTTP.Mocks {
		out = append(out, m.ID+"@"+strings.TrimPrefix(m.Source, "reg.example/team/"))
	}
	return out
}

func wantStrings(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n  got:  %s\n  want: %s", what, strings.Join(got, "\n        "), strings.Join(want, "\n        "))
	}
}

func mergeErr(t *testing.T, local *config.Config, packs ...pack.PackConfig) string {
	t.Helper()
	_, err := pack.MergePacks(local, packs)
	if err == nil {
		t.Fatal("MergePacks succeeded, want an error")
	}
	return err.Error()
}

func mergeOK(t *testing.T, local *config.Config, packs ...pack.PackConfig) *pack.MergeResult {
	t.Helper()
	res, err := pack.MergePacks(local, packs)
	if err != nil {
		t.Fatalf("MergePacks: %v", err)
	}
	return res
}

// --- resolveIDs ---------------------------------------------------------------

// TestIDWinnerIsLocalElseTheLastPack: of all the definitions of an id, the
// local config's is served; without one, the LAST-declared pack's — not the
// first's, and not the second's of three.
func TestIDWinnerIsLocalElseTheLastPack(t *testing.T) {
	packs := func() []pack.PackConfig {
		return []pack.PackConfig{
			sPack(t, "a", httpOnly(8080, hm("a-only", "GET", "/a"), hm("pay", "GET", "/pay"))),
			sPack(t, "b", httpOnly(8080, hm("pay", "GET", "/pay"), hm("b-only", "GET", "/b"))),
			sPack(t, "c", httpOnly(8080, hm("pay", "GET", "/pay"), hm("c-only", "GET", "/c"))),
		}
	}
	for _, tc := range []struct {
		name  string
		local *config.Config
	}{
		{"the local config declares http", httpOnly(8080)},
		{"no http in the local config", &config.Config{}},
	} {
		res := mergeOK(t, tc.local, packs()...)
		wantStrings(t, tc.name+": served", served(tc.local), []string{"a-only@a", "b-only@b", "pay@c", "c-only@c"})
		wantStrings(t, tc.name+": warnings", res.Warnings, []string{
			`http mock "pay" from ` + lbl("c") + ` overrides the one from ` + lbl("a"),
			`http mock "pay" from ` + lbl("c") + ` overrides the one from ` + lbl("b"),
		})
		for i, want := range []struct{ mocks, overridden int }{{1, 1}, {1, 1}, {2, 0}} {
			if sum := res.Packs[i]; sum.Mocks["http"] != want.mocks || sum.Overridden != want.overridden {
				t.Errorf("%s: summary of pack %d: %d http mocks, %d overridden; want %d and %d", tc.name, i, sum.Mocks["http"], sum.Overridden, want.mocks, want.overridden)
			}
		}
	}

	// With a local definition, that one — whatever the packs' order.
	local := httpOnly(8080, hm("l-only", "GET", "/l"), hm("pay", "GET", "/pay"))
	res := mergeOK(t, local, packs()...)
	wantStrings(t, "served", served(local), []string{"l-only@", "pay@", "a-only@a", "b-only@b", "c-only@c"})
	wantStrings(t, "warnings", res.Warnings, []string{
		`http mock "pay" from local config overrides the one from ` + lbl("a"),
		`http mock "pay" from local config overrides the one from ` + lbl("b"),
		`http mock "pay" from local config overrides the one from ` + lbl("c"),
	})
	for i := range res.Packs {
		if sum := res.Packs[i]; sum.Mocks["http"] != 1 || sum.Overridden != 1 {
			t.Errorf("summary of pack %d = %+v", i, sum)
		}
	}
	if line := res.Packs[0].String(); line != lbl("a")+": 1 http mock, 1 overridden" {
		t.Errorf("summary line = %q", line)
	}
}

// TestIDsAreScopedToProtocolAndServer: an id only collides with the same id
// on the same protocol's shared server. The same id in another protocol, or
// on a pack's own server, is a different mock.
func TestIDsAreScopedToProtocolAndServer(t *testing.T) {
	// Another protocol.
	local := httpOnly(8080, hm("x", "GET", "/x"))
	p := &config.Config{}
	p.Protocols.WebSocket = &config.WebSocketConfig{Enabled: true, Port: 8081, Mocks: []config.WebSocketMock{{ID: "x", Path: "/x"}}}
	p.Protocols.CoAP = &config.CoAPConfig{Enabled: true, Port: 5683, Mocks: []config.CoAPMock{{ID: "x", Method: "GET", Path: "/x"}}}
	res := mergeOK(t, local, sPack(t, "a", p))
	if len(res.Warnings) != 0 || len(local.Protocols.HTTP.Mocks) != 1 || len(local.Protocols.WebSocket.Mocks) != 1 || len(local.Protocols.CoAP.Mocks) != 1 {
		t.Fatalf("warnings %q; http %d, websocket %d, coap %d mocks", res.Warnings, len(local.Protocols.HTTP.Mocks), len(local.Protocols.WebSocket.Mocks), len(local.Protocols.CoAP.Mocks))
	}

	// A later pack's own server: its "x" does not take the id from the pack
	// that shares the local server — and the same path there is no conflict.
	ws := func(port int, mocks ...config.WebSocketMock) *config.Config {
		return &config.Config{Protocols: config.ProtocolsConfig{WebSocket: &config.WebSocketConfig{Enabled: true, Port: port, Mocks: mocks}}}
	}
	local = ws(8081, config.WebSocketMock{ID: "l", Path: "/local"})
	a := sPack(t, "a", ws(8081, config.WebSocketMock{ID: "x", Path: "/a"}))
	b := sPack(t, "b", ws(9001, config.WebSocketMock{ID: "x", Path: "/a"}, config.WebSocketMock{ID: "l", Path: "/local"}))
	res = mergeOK(t, local, a, b)
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %q, want none: nothing is overridden", res.Warnings)
	}
	got := local.Protocols.WebSocket.Mocks
	if len(got) != 2 || got[0].ID != "l" || got[0].Source != "" || got[1].ID != "x" || got[1].Source != src("a") {
		t.Fatalf("websocket mocks of the shared server = %+v", got)
	}
	if len(local.PackServers) != 1 || len(local.PackServers[0].Protocols.WebSocket.Mocks) != 2 || local.PackServers[0].Protocols.WebSocket.Port != 9001 {
		t.Fatalf("pack servers = %+v", local.PackServers)
	}
	if res.Packs[0].Overridden+res.Packs[1].Overridden != 0 || res.Packs[0].Mocks["websocket"] != 1 || res.Packs[1].Mocks["websocket"] != 2 {
		t.Errorf("summaries = %+v", res.Packs)
	}
	wantStrings(t, "servers of b", res.Packs[1].Servers, []string{"websocket on :9001"})
	if line := res.Packs[1].String(); line != lbl("b")+": 2 websocket mocks; own servers, with the pack's settings: websocket on :9001" {
		t.Errorf("summary line = %q", line)
	}
}

// --- mergeShared ----------------------------------------------------------------

// TestMergeOrderAndOverrideWarnings: the local mocks first, then each pack's
// in pack order and pack-internal order; a winner stays at its own place in
// its own source; one warning per dropped mock, which says where the winner
// answers when that is not where the dropped one did.
func TestMergeOrderAndOverrideWarnings(t *testing.T) {
	local := httpOnly(8080, hm("l1", "GET", "/l1"), hm("dup", "GET", "/dup-local"), hm("any", "", "/any-local"), hm("moved", "GET", "/moved"), hm("same", "GET", "/same"))
	ac := httpOnly(8080, hm("a1", "GET", "/a1"), hm("dup", "GET", "/dup-a"), hm("a2", "GET", "/a2"), hm("both", "GET", "/both"), hm("any", "POST", "/any-a"), hm("moved", "GET", "/moved"), hm("same", "GET", "/same"))
	ac.Protocols.HTTP.Listeners = []config.HTTPListener{{Name: "alt", Port: 9000}}
	ac.Protocols.HTTP.Mocks[5].Listener = "alt"
	a := sPack(t, "a", ac)
	b := sPack(t, "b", httpOnly(8080, hm("b1", "GET", "/b1"), hm("both", "GET", "/both"), hm("b2", "GET", "/b2")))
	res := mergeOK(t, local, a, b)

	wantStrings(t, "served, in order", served(local), []string{"l1@", "dup@", "any@", "moved@", "same@", "a1@a", "a2@a", "b1@b", "both@b", "b2@b"})
	const tail = " is no longer answered by this id, so add a mock for it if you still need one there"
	wantStrings(t, "warnings", res.Warnings, []string{
		`http mock "dup" from local config overrides the one from ` + lbl("a") + `, and stays where local config defines it (GET /dup-local on port 8080): GET /dup-a on port 8080` + tail,
		`http mock "both" from ` + lbl("b") + ` overrides the one from ` + lbl("a"),
		`http mock "any" from local config overrides the one from ` + lbl("a") + `, and stays where local config defines it (* /any-local on port 8080): POST /any-a on port 8080` + tail,
		`http mock "moved" from local config overrides the one from ` + lbl("a") + `, and stays where local config defines it (GET /moved on port 8080): GET /moved on port 9000` + tail,
		`http mock "same" from local config overrides the one from ` + lbl("a"),
	})
	if sum := res.Packs[0]; sum.Mocks["http"] != 2 || sum.Overridden != 5 {
		t.Errorf("summary of a = %+v", sum)
	}
	if sum := res.Packs[1]; sum.Mocks["http"] != 3 || sum.Overridden != 0 {
		t.Errorf("summary of b = %+v", sum)
	}
	// The local mocks are the local config's own, untouched.
	for _, m := range local.Protocols.HTTP.Mocks[:5] {
		if m.Source != "" || m.Listener != "" || m.Request.PathPrefix != "" {
			t.Errorf("local mock %q changed: %+v", m.ID, m)
		}
	}
}

// TestMergePlacesInOverrideWarnings: the "where" of the override warning for
// every protocol that has one.
func TestMergePlacesInOverrideWarnings(t *testing.T) {
	for _, tc := range []struct {
		name        string
		local, pack config.ProtocolsConfig
		won, lost   string
	}{
		{"websocket",
			config.ProtocolsConfig{WebSocket: &config.WebSocketConfig{Enabled: true, Port: 1, Mocks: []config.WebSocketMock{{ID: "x", Path: "/l"}}}},
			config.ProtocolsConfig{WebSocket: &config.WebSocketConfig{Enabled: true, Port: 1, Mocks: []config.WebSocketMock{{ID: "x", Path: "/p"}}}},
			"path /l", "path /p"},
		{"coap",
			config.ProtocolsConfig{CoAP: &config.CoAPConfig{Enabled: true, Port: 1, Mocks: []config.CoAPMock{{ID: "x", Method: "GET", Path: "/l"}}}},
			config.ProtocolsConfig{CoAP: &config.CoAPConfig{Enabled: true, Port: 1, Mocks: []config.CoAPMock{{ID: "x", Method: "PUT", PathRegex: "^/p"}}}},
			"GET /l", "PUT re:^/p"},
		{"grpc",
			config.ProtocolsConfig{GRPC: &config.GRPCConfig{Enabled: true, Port: 1, Services: []config.GRPCService{{Mocks: []config.GRPCMock{{ID: "x", Method: "/s.S/L"}}}}}},
			config.ProtocolsConfig{GRPC: &config.GRPCConfig{Enabled: true, Port: 1, Services: []config.GRPCService{{Mocks: []config.GRPCMock{{ID: "x", Method: "/s.S/P"}}}}}},
			"method /s.S/L", "method /s.S/P"},
		{"graphql",
			config.ProtocolsConfig{GraphQL: &config.GraphQLConfig{Enabled: true, Port: 1, Mocks: []config.GraphQLMock{{ID: "x", OperationType: "query", OperationName: "L"}}}},
			config.ProtocolsConfig{GraphQL: &config.GraphQLConfig{Enabled: true, Port: 1, Mocks: []config.GraphQLMock{{ID: "x", OperationName: "P"}}}},
			"operation query L", "operation P"},
		{"graphql",
			config.ProtocolsConfig{GraphQL: &config.GraphQLConfig{Enabled: true, Port: 1, Mocks: []config.GraphQLMock{{ID: "x"}}}},
			config.ProtocolsConfig{GraphQL: &config.GraphQLConfig{Enabled: true, Port: 1, Mocks: []config.GraphQLMock{{ID: "x", OperationType: "mutation", OperationName: "P"}}}},
			"every operation", "operation mutation P"},
	} {
		local := &config.Config{Protocols: tc.local}
		res := mergeOK(t, local, sPack(t, "a", &config.Config{Protocols: tc.pack}))
		want := fmt.Sprintf(`%s mock "x" from local config overrides the one from %s, and stays where local config defines it (%s): %s is no longer answered by this id, so add a mock for it if you still need one there`,
			tc.name, lbl("a"), tc.won, tc.lost)
		wantStrings(t, tc.name+" warnings", res.Warnings, []string{want})
	}
}

// TestMergeGRPCServicesKeepTheirShape: a pack's gRPC mocks stay in their
// services. A service keeps the mocks that are served; one that had mocks
// and lost them all is not added; one that never had mocks (a proto only)
// is.
func TestMergeGRPCServicesKeepTheirShape(t *testing.T) {
	gm := func(id, method string) config.GRPCMock { return config.GRPCMock{ID: id, Method: method} }
	local := &config.Config{}
	local.Protocols.GRPC = &config.GRPCConfig{Enabled: true, Port: 50051, Services: []config.GRPCService{
		{Proto: "l.proto", Mocks: []config.GRPCMock{gm("keep", "/l.L/Keep"), gm("m2", "/p.P/Two"), gm("m3", "/p.P/LocalThree")}},
	}}
	pc := &config.Config{}
	pc.Protocols.GRPC = &config.GRPCConfig{Enabled: true, Port: 50051, Services: []config.GRPCService{
		{Proto: "a.proto", Mocks: []config.GRPCMock{gm("m1", "/p.P/One"), gm("m2", "/p.P/Two"), gm("m4", "/p.P/Four")}},
		{Proto: "b.proto", Mocks: []config.GRPCMock{gm("m3", "/p.P/Three")}},
		{Proto: "c.proto"},
	}}
	res := mergeOK(t, local, sPack(t, "a", pc))

	var got []string
	for _, svc := range local.Protocols.GRPC.Services {
		ids := []string{}
		for _, m := range svc.Mocks {
			ids = append(ids, m.ID)
		}
		got = append(got, svc.Proto+":"+strings.Join(ids, ","))
	}
	wantStrings(t, "services", got, []string{"l.proto:keep,m2,m3", "a.proto:m1,m4", "c.proto:"})
	wantStrings(t, "warnings", res.Warnings, []string{
		`grpc mock "m2" from local config overrides the one from ` + lbl("a"),
		`grpc mock "m3" from local config overrides the one from ` + lbl("a") + `, and stays where local config defines it (method /p.P/LocalThree): method /p.P/Three is no longer answered by this id, so add a mock for it if you still need one there`,
	})
	if sum := res.Packs[0]; sum.Mocks["grpc"] != 2 || sum.Overridden != 2 {
		t.Errorf("summary = %+v", sum)
	}
	// The pack's own config still has its three mocks in the first service.
	if n := len(pc.Protocols.GRPC.Services[0].Mocks); n != 3 {
		t.Errorf("the pack's first service now has %d mocks", n)
	}
}

// TestMergeKeepsAnIDLessMock: MergePacks does not rely on the pack rules. A
// mock without an id (which LoadPackConfig refuses in a pack) overrides
// nothing and is overridden by nothing — and is still checked for overlaps.
func TestMergeKeepsAnIDLessMock(t *testing.T) {
	local := httpOnly(8080, hm("", "GET", "/l-anon"), hm("l", "GET", "/l"))
	a := sPack(t, "a", httpOnly(8080, hm("", "GET", "/a-anon"), hm("", "GET", "/a-anon2")))
	b := sPack(t, "b", httpOnly(8080, hm("", "GET", "/b-anon")))
	res := mergeOK(t, local, a, b)
	wantStrings(t, "served", served(local), []string{"@", "l@", "@a", "@a", "@b"})
	if len(res.Warnings) != 0 || res.Packs[0].Overridden != 0 || res.Packs[0].Mocks["http"] != 2 || res.Packs[1].Mocks["http"] != 1 {
		t.Errorf("warnings %q, summaries %+v", res.Warnings, res.Packs)
	}

	// An id-less mock is a claim like any other, on either side.
	for _, tc := range []struct {
		local, pack config.HTTPMock
		want        string
	}{
		{hm("", "GET", "/pay"), hm("p", "GET", "/pay"), `path "/pay" is claimed by both local config and ` + lbl("a") + ` (mock "p")`},
		{hm("l", "GET", "/pay"), hm("", "GET", "/pay"), `path "/pay" is claimed by both local config (mock "l") and ` + lbl("a") + `. `},
		{hm("", "GET", "/pay"), hm("", "GET", "/pay"), `path "/pay" is claimed by both local config and ` + lbl("a") + `. `},
	} {
		if err := mergeErr(t, httpOnly(8080, tc.local), sPack(t, "a", httpOnly(8080, tc.pack))); !strings.Contains(err, "pack: http conflict on port 8080: "+tc.want) {
			t.Errorf("err = %s\nwant it to say: %s", err, tc.want)
		}
	}
	// Between two packs, too.
	err := mergeErr(t, httpOnly(8080), sPack(t, "a", httpOnly(8080, hm("", "GET", "/pay"))), sPack(t, "b", httpOnly(8080, hm("", "GET", "/pay"))))
	if !strings.Contains(err, `path "/pay" is claimed by both `+lbl("a")+` and `+lbl("b")) || !strings.Contains(err, "give one of the packs a path_prefix") {
		t.Errorf("err = %s", err)
	}
}

// TestMergeSameSourceNeverConflicts: a source may answer one request with
// several mocks (methods, a catch-all behind specific mocks); only different
// sources are checked against each other, per port.
func TestMergeSameSourceNeverConflicts(t *testing.T) {
	local := httpOnly(8080, hm("l-get", "GET", "/l"), hm("l-post", "POST", "/l"), hm("l-all", "", "/l/*"), hm("l-in", "GET", "/l/in"))
	a := sPack(t, "a", httpOnly(9000, hm("a-get", "GET", "/l"), hm("a-post", "POST", "/l"), hm("a-all", "", "*")))
	res := mergeOK(t, local, a)
	if len(res.Warnings) != 0 || len(local.Protocols.HTTP.Mocks) != 7 {
		t.Fatalf("warnings %q, %d mocks", res.Warnings, len(local.Protocols.HTTP.Mocks))
	}
	// The same pack on the local port: now it is two sources on one port.
	err := mergeErr(t, httpOnly(8080, hm("l-get", "GET", "/l")), sPack(t, "a", httpOnly(8080, hm("a-get", "GET", "/l"))))
	if !strings.Contains(err, "http conflict on port 8080") ||
		!strings.Contains(err, "give the pack a path_prefix (its mocks then answer only under that prefix) or a port_offset (it then gets a port of its own), or give the two mocks the same id") {
		t.Errorf("err = %s", err)
	}
	// A third source is checked against EVERY mock already on the port, not
	// just the first one.
	err = mergeErr(t, httpOnly(8080, hm("l1", "GET", "/one"), hm("l2", "GET", "/two")), sPack(t, "a", httpOnly(8080, hm("a1", "GET", "/three"), hm("a2", "GET", "/two"))))
	if !strings.Contains(err, `path "/two" is claimed by both local config (mock "l2") and `+lbl("a")+` (mock "a2")`) {
		t.Errorf("err = %s", err)
	}
}

// TestMergeUndeclaredListenerIsNotACLaim: a local mock on a listener the
// config does not declare is served nowhere (config.Validate reports it), so
// it claims nothing — in particular not on the default port.
func TestMergeUndeclaredListenerIsNotAClaim(t *testing.T) {
	ghost := hm("ghost", "GET", "/pay")
	ghost.Listener = "nowhere"
	local := httpOnly(8080, ghost)
	mergeOK(t, local, sPack(t, "a", httpOnly(8080, hm("pay", "GET", "/pay"))))
	wantStrings(t, "served", served(local), []string{"ghost@", "pay@a"})
}

// --- the surfaces of CoAP, gRPC and GraphQL through the merge --------------------

func coapOnly(port int, mocks ...config.CoAPMock) *config.Config {
	return &config.Config{Protocols: config.ProtocolsConfig{CoAP: &config.CoAPConfig{Enabled: true, Port: port, Mocks: mocks}}}
}

// TestMergeCoAPSurfaces: CoAP mocks are checked for overlaps like HTTP mocks
// — path, pattern, path_regex and the pack's path_prefix.
func TestMergeCoAPSurfaces(t *testing.T) {
	cm := func(id, path string) config.CoAPMock { return config.CoAPMock{ID: id, Method: "GET", Path: path} }
	re := func(id, regex string) config.CoAPMock {
		return config.CoAPMock{ID: id, Method: "GET", PathRegex: regex}
	}
	prefix := func(p string) func(*pack.Spec) { return func(s *pack.Spec) { s.PathPrefix = p } }
	for _, tc := range []struct {
		name        string
		local, pack config.CoAPMock
		mod         func(*pack.Spec)
		want        string // "" = no conflict
	}{
		{"same path", cm("l", "/sensors/temp"), cm("p", "/sensors/temp"), nil, `path "/sensors/temp" is claimed by both local config (mock "l") and ` + lbl("a") + ` (mock "p")`},
		{"same path, other method", config.CoAPMock{ID: "l", Method: "PUT", Path: "/s"}, cm("p", "/s"), nil, `path "/s" is claimed by both`},
		{"different paths", cm("l", "/sensors/temp"), cm("p", "/sensors/hum"), nil, ""},
		{"local pattern", cm("l", "/sensors/{id}"), cm("p", "/sensors/temp"), nil, `path "/sensors/{id}" of local config (mock "l") overlaps path "/sensors/temp" of ` + lbl("a") + ` (mock "p") (both would answer /sensors/temp)`},
		{"pack wildcard", cm("l", "/sensors/temp"), cm("p", "/sensors/*"), nil, `overlaps path "/sensors/*"`},
		{"pack regex", cm("l", "/sensors/temp"), re("p", "^/sensors/"), nil, `"re:^/sensors/" is a regex or match-all`},
		{"pack regex elsewhere", cm("l", "/other/temp"), re("p", "^/sensors/"), nil, ""},
		{"local regex", re("l", "temp$"), cm("p", "/sensors/temp"), nil, `"re:temp$" is a regex or match-all`},
		{"pack match-all", cm("l", "/sensors/temp"), cm("p", "*"), nil, `"* (every path)" is a regex or match-all`},
		// A path_prefix confines the pack's CoAP paths.
		{"prefix moves the pack away", cm("l", "/x"), cm("p", "/x"), prefix("/pay"), ""},
		{"prefix moves the pack onto a local path", cm("l", "/pay/x"), cm("p", "/x"), prefix("/pay"), `path "/pay/x" is claimed by both`},
		{"prefix is whole segments", cm("l", "/payments/x"), cm("p", "*"), prefix("/pay"), ""},
		{"prefixed match-all", cm("l", "/pay/deep/x"), cm("p", "*"), prefix("/pay"), `overlaps path "/pay/*"`},
		{"prefixed regex", cm("l", "/pay/x1"), re("p", `^/x\d$`), prefix("/pay"), `choose a path_prefix that no other source serves anything under`},
		{"prefixed regex stays inside", cm("l", "/x1"), re("p", `^/x\d$`), prefix("/pay"), ""},
	} {
		local := coapOnly(5683, tc.local)
		var mods []func(*pack.Spec)
		if tc.mod != nil {
			mods = append(mods, tc.mod)
		}
		p := sPack(t, "a", coapOnly(5683, tc.pack), mods...)
		_, err := pack.MergePacks(local, []pack.PackConfig{p})
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.want == "":
			got := local.Protocols.CoAP.Mocks
			if len(got) != 2 || got[1].Source != src("a") || got[1].Path != tc.pack.Path || got[1].PathRegex != tc.pack.PathRegex || got[1].PathPrefix != p.Spec.PathPrefix {
				t.Errorf("%s: coap mocks = %+v", tc.name, got)
			}
		case err == nil:
			t.Errorf("%s: merged, want a conflict saying %s", tc.name, tc.want)
		case !strings.Contains(err.Error(), "pack: coap conflict on port 5683: ") || !strings.Contains(err.Error(), tc.want):
			t.Errorf("%s: err = %v\nwant a coap conflict saying %s", tc.name, err, tc.want)
		case len(local.Protocols.CoAP.Mocks) != 1:
			t.Errorf("%s: the conflict left %d local mocks", tc.name, len(local.Protocols.CoAP.Mocks))
		}
	}

	// Same id: an override, as for every shared protocol.
	local := coapOnly(5683, cm("x", "/sensors/temp"))
	res := mergeOK(t, local, sPack(t, "a", coapOnly(5683, cm("x", "/sensors/temp"), cm("y", "/y"))))
	wantStrings(t, "warnings", res.Warnings, []string{`coap mock "x" from local config overrides the one from ` + lbl("a")})
	if len(local.Protocols.CoAP.Mocks) != 2 {
		t.Errorf("coap mocks = %+v", local.Protocols.CoAP.Mocks)
	}

	// Two packs conflict with each other just the same.
	err := mergeErr(t, &config.Config{}, sPack(t, "a", coapOnly(5683, cm("a1", "/s"))), sPack(t, "b", coapOnly(5683, cm("b1", "/s"))))
	if !strings.Contains(err, "coap conflict on port 5683") || !strings.Contains(err, lbl("a")+` (mock "a1") and `+lbl("b")+` (mock "b1")`) {
		t.Errorf("err = %s", err)
	}

	// On another port the pack runs its own CoAP server: no surface is shared.
	local = coapOnly(5683, cm("l", "/s"))
	res = mergeOK(t, local, sPack(t, "a", coapOnly(5684, cm("p", "/s"))))
	if len(local.Protocols.CoAP.Mocks) != 1 || len(local.PackServers) != 1 || len(res.Warnings) != 0 {
		t.Errorf("coap mocks %+v, pack servers %+v, warnings %q", local.Protocols.CoAP.Mocks, local.PackServers, res.Warnings)
	}
}

// TestMergeHTTPPathRegexIsAClaim: an HTTP path_regex (the field, not the
// "re:" prefix) is part of the surface.
func TestMergeHTTPPathRegexIsAClaim(t *testing.T) {
	re := hm("p", "GET", "")
	re.Request.PathRegex = "^/users/"
	err := mergeErr(t, httpOnly(8080, hm("l", "GET", "/users/42")), sPack(t, "a", httpOnly(8080, re)))
	if !strings.Contains(err, `path "/users/42" of local config (mock "l") overlaps path "re:^/users/" of `+lbl("a")+` (mock "p") (both would answer /users/42)`) {
		t.Errorf("err = %s", err)
	}
	local := httpOnly(8080, hm("l", "GET", "/orders/42"))
	mergeOK(t, local, sPack(t, "a", httpOnly(8080, re)))

	// Confined by the pack's prefix: checked under it, and only there.
	prefixed := func(s *pack.Spec) { s.PathPrefix = "/v1" }
	err = mergeErr(t, httpOnly(8080, hm("l", "GET", "/v1/users/42")), sPack(t, "a", httpOnly(8080, re), prefixed))
	if !strings.Contains(err, "http conflict on port 8080") {
		t.Errorf("err = %s", err)
	}
	mergeOK(t, httpOnly(8080, hm("l", "GET", "/users/42")), sPack(t, "a", httpOnly(8080, re), prefixed))
}

func TestMergeGRPCSurfaces(t *testing.T) {
	g := func(mocks ...config.GRPCMock) *config.Config {
		return &config.Config{Protocols: config.ProtocolsConfig{GRPC: &config.GRPCConfig{Enabled: true, Port: 50051, Services: []config.GRPCService{{Mocks: mocks}}}}}
	}
	gm := func(id, method string) config.GRPCMock { return config.GRPCMock{ID: id, Method: method} }
	for _, tc := range []struct {
		local, pack string
		want        string
	}{
		{"/p.P/A", "/p.P/A", `method "/p.P/A" is claimed by both local config (mock "l") and ` + lbl("a") + ` (mock "p")`},
		{"/p.P/A", "/p.P/B", ""},
		{"*", "/p.P/B", `method "*" of local config (mock "l") overlaps method "/p.P/B" of ` + lbl("a") + ` (mock "p")`},
		{"/p.P/A", "*", `method "/p.P/A" of local config (mock "l") overlaps method "*" of ` + lbl("a") + ` (mock "p")`},
		// A local mock without a method answers nothing today, and is held
		// to claim everything all the same.
		{"", "/p.P/B", `method "*" of local config (mock "l") overlaps method "/p.P/B"`},
	} {
		local := g(gm("l", tc.local))
		_, err := pack.MergePacks(local, []pack.PackConfig{sPack(t, "a", g(gm("p", tc.pack)))})
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%q vs %q: %v", tc.local, tc.pack, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), "pack: grpc conflict on port 50051: "+tc.want)):
			t.Errorf("%q vs %q: err = %v\nwant: %s", tc.local, tc.pack, err, tc.want)
		case tc.want != "" && !strings.Contains(err.Error(), "give the pack a port_offset (it then gets a grpc server of its own), or give the two mocks the same id"):
			t.Errorf("%q vs %q: advice missing: %v", tc.local, tc.pack, err)
		}
	}
}

func TestMergeGraphQLSurfaces(t *testing.T) {
	g := func(mocks ...config.GraphQLMock) *config.Config {
		return &config.Config{Protocols: config.ProtocolsConfig{GraphQL: &config.GraphQLConfig{Enabled: true, Port: 4000, Mocks: mocks}}}
	}
	type op struct{ typ, name string }
	for _, tc := range []struct {
		local, pack op
		conflict    bool
	}{
		{op{"query", "GetUser"}, op{"query", "GetUser"}, true},
		{op{"query", "GetUser"}, op{"Query", "GetUser"}, true}, // the type is case-insensitive
		{op{"query", "GetUser"}, op{"mutation", "GetUser"}, false},
		{op{"", "GetUser"}, op{"mutation", "GetUser"}, true}, // no type: every type
		{op{"mutation", "GetUser"}, op{"", "GetUser"}, true},
		{op{"query", "GetUser"}, op{"query", "GetOrder"}, false},
		{op{"query", "Get*"}, op{"query", "GetOrder"}, true},
		{op{"query", "GetOrder"}, op{"query", "Get*"}, true},
		{op{"query", "List*"}, op{"query", "GetOrder"}, false},
		{op{"query", ""}, op{"query", "GetOrder"}, true}, // no name: every name
		{op{"query", "GetOrder"}, op{"query", ""}, true},
		{op{"", ""}, op{"subscription", "Anything"}, true},
		{op{"query", "re:^Get"}, op{"query", "GetOrder"}, true},
		{op{"query", "re:^List"}, op{"query", "GetOrder"}, false},
		{op{"query", "re:^List"}, op{"query", "Get*"}, true}, // cannot be ruled out
		{op{"query", "Get*"}, op{"query", "GetOrder*"}, true},
		{op{"query", "GetOrder*"}, op{"query", "Get*"}, true},
		{op{"query", "GetUser*"}, op{"query", "GetOrder*"}, false},
	} {
		local := g(config.GraphQLMock{ID: "l", OperationType: tc.local.typ, OperationName: tc.local.name})
		_, err := pack.MergePacks(local, []pack.PackConfig{sPack(t, "a", g(config.GraphQLMock{ID: "p", OperationType: tc.pack.typ, OperationName: tc.pack.name}))})
		if tc.conflict != (err != nil) {
			t.Errorf("%+v vs %+v: err = %v, want conflict = %v", tc.local, tc.pack, err, tc.conflict)
		} else if err != nil && !strings.Contains(err.Error(), "pack: graphql conflict on port 4000: operation ") {
			t.Errorf("%+v vs %+v: err = %v", tc.local, tc.pack, err)
		}
	}
	// The message for the catch-all.
	err := mergeErr(t, g(config.GraphQLMock{ID: "l"}), sPack(t, "a", g(config.GraphQLMock{ID: "p", OperationType: "query", OperationName: "X"})))
	if !strings.Contains(err, `operation "* (every operation)" of local config (mock "l") overlaps operation "query X" of `+lbl("a")+` (mock "p")`) {
		t.Errorf("err = %s", err)
	}
}

// --- restrict (capabilities) ------------------------------------------------------

// TestCapabilitiesOverEverySubset runs a pack that uses everything a
// capability gates through every subset of allow: — each capability opens
// exactly its own thing, and the summary says what happened to each.
func TestCapabilitiesOverEverySubset(t *testing.T) {
	for _, counts := range []struct{ hooksA, hooksB, traps, faulty int }{{2, 1, 1, 2}, {1, 0, 2, 1}} {
		build := func() *config.Config {
			a, b := hm("a", "GET", "/a"), hm("b", "GET", "/b")
			for i := 0; i < counts.hooksA; i++ {
				a.Webhooks = append(a.Webhooks, config.Webhook{URL: fmt.Sprintf("https://hooks.example/a%d", i)})
			}
			for i := 0; i < counts.hooksB; i++ {
				b.Webhooks = append(b.Webhooks, config.Webhook{URL: fmt.Sprintf("https://hooks.example/b%d", i)})
			}
			cfg := httpOnly(8080, a, b, hm("c", "GET", "/c"))
			cfg.Protocols.SNMP = &config.SNMPConfig{Enabled: true, Port: 1161}
			for i := 0; i < counts.traps; i++ {
				cfg.Protocols.SNMP.Traps = append(cfg.Protocols.SNMP.Traps, config.SNMPTrap{ID: fmt.Sprintf("t%d", i), Target: "192.0.2.1:162", OID: "1.3.6"})
			}
			cfg.Scenarios = []config.Scenario{{ID: "plain", Patches: []config.MockPatch{{MockID: "a", Status: 500}}}}
			for i := 0; i < counts.faulty; i++ {
				cfg.Scenarios = append(cfg.Scenarios, config.Scenario{ID: fmt.Sprintf("f%d", i), Faults: &config.ProtocolFaults{HTTP: &config.HTTPFault{ErrorRate: 1}}})
			}
			return cfg
		}
		plural := func(n int, one, many string) string {
			if n == 1 {
				return "1 " + one
			}
			return fmt.Sprintf("%d %s", n, many)
		}
		hooks := counts.hooksA + counts.hooksB
		nHooks, nTraps, nFaults := plural(hooks, "webhook", "webhooks"), plural(counts.traps, "SNMP trap", "SNMP traps"), plural(counts.faulty, "scenario", "scenarios")

		for mask := 0; mask < 1<<len(pack.Capabilities); mask++ {
			var caps []pack.Capability
			has := map[pack.Capability]bool{}
			for i, c := range pack.Capabilities {
				if mask&(1<<i) != 0 {
					caps = append(caps, c)
					has[c] = true
				}
			}
			name := fmt.Sprintf("allow %v", caps)
			local := httpOnly(8080, hm("l", "GET", "/l"))
			local.Protocols.HTTP.Mocks[0].Webhooks = []config.Webhook{{URL: "http://127.0.0.1:9/local"}}
			local.Scenarios = []config.Scenario{{ID: "local-faults", Faults: &config.ProtocolFaults{HTTP: &config.HTTPFault{ErrorRate: 1}}}}
			res := mergeOK(t, local, sPack(t, "a", build(), allow(caps...)))

			var wantDisabled, wantGranted []string
			switch {
			case !has[pack.CapWebhooks]:
				wantDisabled = append(wantDisabled, nHooks+" disabled (allow with allow: [webhooks])")
			case has[pack.CapLocalNetwork]:
				wantGranted = append(wantGranted, nHooks+" allowed, to any address")
			default:
				wantGranted = append(wantGranted, nHooks+" allowed, to public addresses only")
			}
			switch {
			case has[pack.CapSNMPTraps] && has[pack.CapLocalNetwork]:
				wantGranted = append(wantGranted, nTraps+" allowed, to any address")
			case has[pack.CapSNMPTraps]:
				wantGranted = append(wantGranted, nTraps+" allowed, to public addresses only")
			default:
				wantDisabled = append(wantDisabled, nTraps+" disabled (allow with allow: [snmp-traps])")
			}
			if has[pack.CapGlobalFaults] {
				wantGranted = append(wantGranted, "protocol-wide faults of "+nFaults+" allowed")
			} else {
				wantDisabled = append(wantDisabled, "protocol-wide faults of "+nFaults+" disabled (allow with allow: [global-faults])")
			}
			sum := res.Packs[0]
			wantStrings(t, name+": disabled", sum.Disabled, wantDisabled)
			wantStrings(t, name+": granted", sum.Granted, wantGranted)
			var wantWarnings []string
			for _, d := range wantDisabled {
				wantWarnings = append(wantWarnings, lbl("a")+": "+d)
			}
			wantStrings(t, name+": warnings", res.Warnings, wantWarnings)
			// (A trap is an entry of the SNMP server: it counts when it stays.)
			wantLine := lbl("a") + ": 3 http mocks; own servers, with the pack's settings: snmp on :1161"
			if has[pack.CapSNMPTraps] {
				wantLine = fmt.Sprintf("%s: 3 http, %d snmp mocks; own servers, with the pack's settings: snmp on :1161", lbl("a"), counts.traps)
			}
			for _, note := range append(append([]string{}, wantGranted...), wantDisabled...) {
				wantLine += "; " + note
			}
			if got := sum.String(); got != wantLine {
				t.Errorf("%s: summary line\n  got:  %s\n  want: %s", name, got, wantLine)
			}

			// Webhooks.
			mocks := local.Protocols.HTTP.Mocks
			if len(mocks) != 4 || mocks[1].ID != "a" || mocks[2].ID != "b" {
				t.Fatalf("%s: mocks = %+v", name, mocks)
			}
			wantA, wantB := 0, 0
			if has[pack.CapWebhooks] {
				wantA, wantB = counts.hooksA, counts.hooksB
			}
			if len(mocks[1].Webhooks) != wantA || len(mocks[2].Webhooks) != wantB || len(mocks[3].Webhooks) != 0 {
				t.Errorf("%s: %d and %d webhooks left, want %d and %d", name, len(mocks[1].Webhooks), len(mocks[2].Webhooks), wantA, wantB)
			}
			for _, m := range mocks[1:] {
				for i, wh := range m.Webhooks {
					if wh.Source != src("a") || wh.PublicOnly != !has[pack.CapLocalNetwork] || wh.URL != fmt.Sprintf("https://hooks.example/%s%d", m.ID, i) {
						t.Errorf("%s: webhook %d of %q = %+v; want source %q, public only = %v", name, i, m.ID, wh, src("a"), !has[pack.CapLocalNetwork])
					}
				}
			}
			// The local config's webhook is nobody's business.
			if wh := mocks[0].Webhooks; len(wh) != 1 || wh[0].PublicOnly || wh[0].Source != "" {
				t.Errorf("%s: the local webhook changed: %+v", name, wh)
			}

			// SNMP traps.
			wantTraps := 0
			if has[pack.CapSNMPTraps] {
				wantTraps = counts.traps
			}
			if got := local.Protocols.SNMP.Traps; len(got) != wantTraps {
				t.Errorf("%s: %d SNMP traps left, want %d", name, len(got), wantTraps)
			} else {
				for _, tr := range got {
					if tr.Source != src("a") {
						t.Errorf("%s: trap %q has source %q", name, tr.ID, tr.Source)
					}
					if tr.PublicOnly == has[pack.CapLocalNetwork] {
						t.Errorf("%s: trap %q PublicOnly = %v", name, tr.ID, tr.PublicOnly)
					}
				}
			}

			// Protocol-wide faults of scenarios.
			if len(local.Scenarios) != 2+counts.faulty || local.Scenarios[0].Faults == nil {
				t.Fatalf("%s: scenarios = %+v", name, local.Scenarios)
			}
			if sc := local.Scenarios[1]; sc.ID != "plain" || sc.Faults != nil || len(sc.Patches) != 1 || sc.Source != src("a") {
				t.Errorf("%s: scenario without faults = %+v", name, sc)
			}
			for _, sc := range local.Scenarios[2:] {
				if (sc.Faults != nil) != has[pack.CapGlobalFaults] || sc.Source != src("a") {
					t.Errorf("%s: scenario %q faults kept = %v, source %q", name, sc.ID, sc.Faults != nil, sc.Source)
				}
			}
		}
	}

	// A pack that uses none of it: nothing to report.
	res := mergeOK(t, httpOnly(8080), sPack(t, "a", httpOnly(8080, hm("a", "GET", "/a")), allow(pack.Capabilities...)))
	if sum := res.Packs[0]; len(sum.Disabled)+len(sum.Granted)+len(res.Warnings) != 0 || sum.String() != lbl("a")+": 1 http mock" {
		t.Errorf("summary = %+v (%s), warnings %q", sum, sum.String(), res.Warnings)
	}
	// An SNMP block without traps, and one that is absent.
	c := httpOnly(8080, hm("a", "GET", "/a"))
	c.Protocols.SNMP = &config.SNMPConfig{Enabled: true, Port: 1161}
	res = mergeOK(t, httpOnly(8080), sPack(t, "a", c))
	if sum := res.Packs[0]; len(sum.Disabled)+len(sum.Granted) != 0 {
		t.Errorf("summary = %+v", sum)
	}
}

// --- packScenarios ----------------------------------------------------------------

func TestPackScenariosPatchOnlyWhatThePackServes(t *testing.T) {
	patch := func(ids ...string) []config.MockPatch {
		var out []config.MockPatch
		for _, id := range ids {
			out = append(out, config.MockPatch{MockID: id, Status: 503})
		}
		return out
	}
	patched := func(sc config.Scenario) string {
		ids := []string{}
		for _, p := range sc.Patches {
			ids = append(ids, p.MockID)
		}
		return sc.ID + "@" + strings.TrimPrefix(sc.Source, "reg.example/team/") + ":" + strings.Join(ids, ",")
	}
	newLocal := func() *config.Config {
		local := httpOnly(8080, hm("l1", "GET", "/l1"), hm("ov", "GET", "/ov"))
		local.Protocols.WebSocket = &config.WebSocketConfig{Enabled: true, Port: 8081}
		local.Scenarios = []config.Scenario{{ID: "s1", Patches: patch("l1", "ov")}}
		return local
	}
	newA := func(scenarios ...config.Scenario) pack.PackConfig {
		c := httpOnly(8080, hm("a1", "GET", "/a1"), hm("ov", "GET", "/ov"), hm("a2", "GET", "/a2"))
		// A server of the pack's own (another port than the local one) …
		c.Protocols.WebSocket = &config.WebSocketConfig{Enabled: true, Port: 9001, Mocks: []config.WebSocketMock{{ID: "w1", Path: "/w"}}}
		// … and a protocol only the pack has.
		c.Protocols.Redis = &config.RedisConfig{Enabled: true, Port: 6379, Mocks: []config.RedisMock{{ID: "r1", Command: "GET"}}}
		c.Scenarios = scenarios
		return sPack(t, "a", c)
	}
	noLonger := func(pack, scenario, mock string) string {
		return fmt.Sprintf("%s: scenario %q no longer patches mock %q, because that mock is not served from the pack (another source overrides the id, or its protocol is disabled)", lbl(pack), scenario, mock)
	}

	local := newLocal()
	a := newA(
		config.Scenario{ID: "s1", Name: "outage", Patches: patch("a1", "ov", "w1", "r1", "a2")},
		config.Scenario{ID: "empty"},
		config.Scenario{ID: "only-ov", Patches: patch("ov")},
	)
	// A later pack takes a2 from a; its own scenario of the same id patches it.
	bc := httpOnly(8080, hm("a2", "GET", "/a2"), hm("b1", "GET", "/b1"))
	bc.Scenarios = []config.Scenario{{ID: "s1", Patches: patch("b1", "a2")}}
	b := sPack(t, "b", bc)
	res := mergeOK(t, local, a, b)

	var got []string
	for _, sc := range local.Scenarios {
		got = append(got, patched(sc))
	}
	// Kept per source, in declaration order, never merged by id — a scenario
	// left without patches is still the pack's scenario.
	wantStrings(t, "scenarios", got, []string{"s1@:l1,ov", "s1@a:a1,w1,r1", "empty@a:", "only-ov@a:", "s1@b:b1,a2"})
	wantStrings(t, "warnings", res.Warnings, []string{
		noLonger("a", "s1", "ov"),
		noLonger("a", "s1", "a2"),
		noLonger("a", "only-ov", "ov"),
		`http mock "ov" from local config overrides the one from ` + lbl("a"),
		`http mock "a2" from ` + lbl("b") + ` overrides the one from ` + lbl("a"),
	})
	if local.Scenarios[1].Name != "outage" || local.Scenarios[1].Patches[0].Status != 503 {
		t.Errorf("the pack's scenario lost its content: %+v", local.Scenarios[1])
	}

	// A patch for a mock the pack does not define is an error — the local
	// config's, another pack's, or nobody's — and nothing is merged.
	for _, tc := range []struct{ name, mock string }{{"a local mock", "l1"}, {"another pack's mock", "b1"}, {"an unknown mock", "ghost"}, {"no mock", ""}} {
		local := newLocal()
		a := newA(config.Scenario{ID: "ok", Patches: patch("a1")}, config.Scenario{ID: "bad", Patches: patch("a1", tc.mock)})
		err := mergeErr(t, local, a, sPack(t, "b", httpOnly(8080, hm("b1", "GET", "/b1"))))
		want := fmt.Sprintf("pack %s: its scenario %q patches mock %q, which the pack does not define; a pack's scenario may only patch the pack's own mocks", lbl("a"), "bad", tc.mock)
		if err != want {
			t.Errorf("%s: err = %s\nwant %s", tc.name, err, want)
		}
		if len(local.Protocols.HTTP.Mocks) != 2 || len(local.Scenarios) != 1 || len(local.PackServers) != 0 || len(local.Protocols.WebSocket.Mocks) != 0 {
			t.Errorf("%s: the failed merge changed the local config: %d http mocks, %d scenarios, %d pack servers", tc.name, len(local.Protocols.HTTP.Mocks), len(local.Scenarios), len(local.PackServers))
		}
	}
	// The same id defined by the pack makes it the pack's own again, even
	// when the local config overrides it (dropped, not refused).
	local = newLocal()
	mergeOK(t, local, newA(config.Scenario{ID: "x", Patches: patch("ov")}))
	if got := patched(local.Scenarios[1]); got != "x@a:" {
		t.Errorf("scenario = %s", got)
	}
}

// --- shareServer / shareTLS -------------------------------------------------------

// TestSharedServerSettings: a shared server is configured by the local
// config alone. A pack's own setting is ignored (and named); a setting of
// the pack that first declared the server falls back to the default as soon
// as another pack shares it.
func TestSharedServerSettings(t *testing.T) {
	withMax := func(n int64, mocks ...config.HTTPMock) *config.Config {
		c := httpOnly(8080, mocks...)
		c.Protocols.HTTP.MaxBodyBytes = n
		return c
	}
	ignored := func(name, settings string) string {
		return fmt.Sprintf("%s: its http settings (%s) are ignored; the http server is shared, and a shared server is configured by the local config only", lbl(name), settings)
	}
	for _, tc := range []struct {
		name        string
		local, pack int64
		want        []string
	}{
		{"the pack sets what the local config sets differently", 100, 200, []string{ignored("a", "max_body_bytes")}},
		{"the pack sets what the local config leaves alone", 0, 200, []string{ignored("a", "max_body_bytes")}},
		{"the pack agrees with the local config", 100, 100, nil},
		{"the pack leaves it alone", 100, 0, nil},
		{"nobody sets it", 0, 0, nil},
	} {
		local := withMax(tc.local, hm("l", "GET", "/l"))
		res := mergeOK(t, local, sPack(t, "a", withMax(tc.pack, hm("a", "GET", "/a"))))
		if got := local.Protocols.HTTP.MaxBodyBytes; got != tc.local {
			t.Errorf("%s: max_body_bytes = %d, want the local config's %d", tc.name, got, tc.local)
		}
		wantStrings(t, tc.name+": warnings", res.Warnings, tc.want)
	}

	// A pack alone on a server it declared keeps its settings.
	local := &config.Config{}
	res := mergeOK(t, local, sPack(t, "a", withMax(200, hm("a", "GET", "/a"))))
	if local.Protocols.HTTP.MaxBodyBytes != 200 || len(res.Warnings) != 0 {
		t.Errorf("max_body_bytes = %d, warnings %q", local.Protocols.HTTP.MaxBodyBytes, res.Warnings)
	}

	// A second pack sharing it: the first pack's settings fall back to the
	// defaults, with a warning; the second's are ignored like anybody's.
	noLonger := fmt.Sprintf("%s: its http settings (max_body_bytes) no longer apply, because %s shares the http server; a shared server is configured by the local config only — declare protocols.http there to set them", lbl("a"), lbl("b"))
	for _, tc := range []struct {
		name string
		a, b int64
		want []string
	}{
		{"both set it", 200, 300, []string{noLonger, ignored("b", "max_body_bytes")}},
		{"both set it alike", 200, 200, []string{noLonger, ignored("b", "max_body_bytes")}},
		{"only the first sets it", 200, 0, []string{noLonger}},
		{"only the second sets it", 0, 300, []string{ignored("b", "max_body_bytes")}},
		{"neither sets it", 0, 0, nil},
	} {
		local := &config.Config{}
		res := mergeOK(t, local, sPack(t, "a", withMax(tc.a, hm("a", "GET", "/a"))), sPack(t, "b", withMax(tc.b, hm("b", "GET", "/b"))))
		if got := local.Protocols.HTTP.MaxBodyBytes; got != 0 {
			t.Errorf("%s: max_body_bytes = %d, want the default", tc.name, got)
		}
		wantStrings(t, tc.name+": warnings", res.Warnings, tc.want)
		wantStrings(t, tc.name+": served", served(local), []string{"a@a", "b@b"})
	}
	// A third pack: nothing left to reset.
	local = &config.Config{}
	res = mergeOK(t, local, sPack(t, "a", withMax(200, hm("a", "GET", "/a"))), sPack(t, "b", httpOnly(8080, hm("b", "GET", "/b"))), sPack(t, "c", httpOnly(8080, hm("c", "GET", "/c"))))
	wantStrings(t, "three packs: warnings", res.Warnings, []string{noLonger})

	// The local config's settings are never reset, however many packs share.
	local = withMax(100)
	res = mergeOK(t, local, sPack(t, "a", httpOnly(8080, hm("a", "GET", "/a"))), sPack(t, "b", httpOnly(8080, hm("b", "GET", "/b"))))
	if local.Protocols.HTTP.MaxBodyBytes != 100 || len(res.Warnings) != 0 {
		t.Errorf("max_body_bytes = %d, warnings %q", local.Protocols.HTTP.MaxBodyBytes, res.Warnings)
	}

	// Several settings are named together; lists and spec files are not
	// settings.
	pc := withMax(200, hm("a", "GET", "/a"))
	pc.Protocols.HTTP.Record = &config.HTTPRecordConfig{Target: "http://upstream.example"}
	pc.Protocols.HTTP.OpenAPI = "openapi.yaml"
	local = httpOnly(8080)
	res = mergeOK(t, local, sPack(t, "a", pc))
	wantStrings(t, "two settings: warnings", res.Warnings, []string{ignored("a", "max_body_bytes, record")})
	if local.Protocols.HTTP.Record != nil || local.Protocols.HTTP.OpenAPI != "" {
		t.Errorf("a pack's record/openapi setting reached the shared server: %+v", local.Protocols.HTTP)
	}
	// … and a pack that declared the server with them loses them to a sharer.
	local = &config.Config{}
	pc = withMax(0, hm("a", "GET", "/a"))
	pc.Protocols.HTTP.Record = &config.HTTPRecordConfig{Target: "http://upstream.example"}
	res = mergeOK(t, local, sPack(t, "a", pc), sPack(t, "b", httpOnly(8080, hm("b", "GET", "/b"))))
	if local.Protocols.HTTP.Record != nil {
		t.Error("a pack's record setting survived on a shared server")
	}
	wantStrings(t, "record reset: warnings", res.Warnings, []string{strings.Replace(noLonger, "max_body_bytes", "record", 1)})
}

func TestSharedServerTLSAndGraphQLPath(t *testing.T) {
	tls := func(cert string) *config.TLSConfig {
		return &config.TLSConfig{Enabled: true, CertFile: cert, KeyFile: "key.pem"}
	}
	ws := func(t *config.TLSConfig, id string) *config.Config {
		return &config.Config{Protocols: config.ProtocolsConfig{WebSocket: &config.WebSocketConfig{Enabled: true, Port: 8081, TLS: t, Mocks: []config.WebSocketMock{{ID: id, Path: "/" + id}}}}}
	}
	// TLS on one side only cannot work.
	err := mergeErr(t, ws(tls("l.pem"), "l"), sPack(t, "a", ws(nil, "a")))
	if want := lbl("a") + " expects websocket on port 8081 without TLS, but local config serves that port with TLS; make the two agree"; err != want {
		t.Errorf("err = %s\nwant %s", err, want)
	}
	err = mergeErr(t, ws(nil, "l"), sPack(t, "a", ws(tls("a.pem"), "a")))
	if want := lbl("a") + " expects websocket on port 8081 with TLS, but local config serves that port without TLS; make the two agree"; err != want {
		t.Errorf("err = %s\nwant %s", err, want)
	}
	// A TLS block that is not enabled is no TLS.
	local := ws(&config.TLSConfig{Enabled: false, CertFile: "l.pem"}, "l")
	if res := mergeOK(t, local, sPack(t, "a", ws(nil, "a"))); len(res.Warnings) != 0 {
		t.Errorf("warnings = %q", res.Warnings)
	}
	if res := mergeOK(t, ws(nil, "l"), sPack(t, "a", ws(&config.TLSConfig{CertFile: "a.pem"}, "a"))); len(res.Warnings) != 0 {
		t.Errorf("warnings = %q", res.Warnings)
	}
	// Both with TLS: the server's stays; a different one is ignored, aloud.
	local = ws(tls("l.pem"), "l")
	res := mergeOK(t, local, sPack(t, "a", ws(tls("a.pem"), "a")))
	wantStrings(t, "warnings", res.Warnings, []string{lbl("a") + ": its TLS settings for websocket on port 8081 are ignored; the port keeps the TLS settings of local config"})
	if local.Protocols.WebSocket.TLS.CertFile != "l.pem" {
		t.Errorf("TLS = %+v", local.Protocols.WebSocket.TLS)
	}
	if res := mergeOK(t, ws(tls("same.pem"), "l"), sPack(t, "a", ws(tls("same.pem"), "a"))); len(res.Warnings) != 0 {
		t.Errorf("warnings = %q", res.Warnings)
	}
	// Between packs the owner named is the pack that declared the server.
	err = mergeErr(t, &config.Config{}, sPack(t, "a", ws(nil, "a")), sPack(t, "b", ws(tls("b.pem"), "b")))
	if want := lbl("b") + " expects websocket on port 8081 with TLS, but " + lbl("a") + " serves that port without TLS; make the two agree"; err != want {
		t.Errorf("err = %s\nwant %s", err, want)
	}

	// HTTP: per port — the default port, a local listener, a listener a pack
	// brought, a server a pack declared.
	httpTLS := func(port int, t *config.TLSConfig, id string) *config.Config {
		c := httpOnly(port, hm(id, "GET", "/"+id))
		c.Protocols.HTTP.TLS = t
		return c
	}
	const advice = "; give the pack a port_offset so it gets its own listener, or make the two agree"
	err = mergeErr(t, httpTLS(8080, nil, "l"), sPack(t, "a", httpTLS(8080, tls("a.pem"), "a")))
	if want := lbl("a") + " expects http on port 8080 with TLS, but local config serves that port without TLS" + advice; err != want {
		t.Errorf("err = %s\nwant %s", err, want)
	}
	local = httpTLS(8080, nil, "l")
	local.Protocols.HTTP.Listeners = []config.HTTPListener{{Name: "secure", Port: 8443, TLS: tls("l.pem")}}
	err = mergeErr(t, local, sPack(t, "a", httpTLS(8443, nil, "a")))
	if want := lbl("a") + " expects http on port 8443 without TLS, but local config serves that port with TLS" + advice; err != want {
		t.Errorf("err = %s\nwant %s", err, want)
	}
	err = mergeErr(t, httpTLS(8080, nil, "l"), sPack(t, "a", httpTLS(9000, nil, "a")), sPack(t, "b", httpTLS(9000, tls("b.pem"), "b")))
	if want := lbl("b") + " expects http on port 9000 with TLS, but " + lbl("a") + " serves that port without TLS" + advice; err != want {
		t.Errorf("err = %s\nwant %s", err, want)
	}
	err = mergeErr(t, &config.Config{}, sPack(t, "a", httpTLS(8080, tls("a.pem"), "a")), sPack(t, "b", httpTLS(8080, nil, "b")))
	if want := lbl("b") + " expects http on port 8080 without TLS, but " + lbl("a") + " serves that port with TLS" + advice; err != want {
		t.Errorf("err = %s\nwant %s", err, want)
	}
	// A new listener takes the pack's TLS; a pack listener keeps its name.
	local = httpTLS(8080, nil, "l")
	pc := httpTLS(9000, tls("a.pem"), "a")
	pc.Protocols.HTTP.Listeners = []config.HTTPListener{{Name: "admin", Port: 9100, TLS: tls("adm.pem")}}
	pc.Protocols.HTTP.Mocks = append(pc.Protocols.HTTP.Mocks, config.HTTPMock{ID: "adm", Listener: "admin", Request: config.HTTPRequest{Path: "/adm"}})
	mergeOK(t, local, sPack(t, "a", pc))
	ls := local.Protocols.HTTP.Listeners
	if len(ls) != 2 || ls[0].Name != "pack-a" || ls[0].Port != 9000 || ls[0].TLS == nil || ls[0].TLS.CertFile != "a.pem" || ls[1].Name != "pack-a-admin" || ls[1].Port != 9100 || ls[1].TLS == nil || ls[1].TLS.CertFile != "adm.pem" {
		t.Errorf("listeners = %+v", ls)
	}
	if m := local.Protocols.HTTP.Mocks; len(m) != 3 || m[1].Listener != "pack-a" || m[2].Listener != "pack-a-admin" {
		t.Errorf("mocks = %+v", m)
	}

	// GraphQL: one endpoint path per server; "" is the default path.
	gq := func(path, id string) *config.Config {
		return &config.Config{Protocols: config.ProtocolsConfig{GraphQL: &config.GraphQLConfig{Enabled: true, Port: 4000, Path: path, Mocks: []config.GraphQLMock{{ID: id, OperationName: id}}}}}
	}
	for _, pair := range [][2]string{{"", "/graphql"}, {"/graphql", ""}, {"", ""}, {"/api", "/api"}} {
		local := gq(pair[0], "l")
		if _, err := pack.MergePacks(local, []pack.PackConfig{sPack(t, "a", gq(pair[1], "a"))}); err != nil {
			t.Errorf("graphql paths %q and %q: %v", pair[0], pair[1], err)
		} else if local.Protocols.GraphQL.Path != pair[0] || len(local.Protocols.GraphQL.Mocks) != 2 {
			t.Errorf("graphql paths %q and %q: merged to %+v", pair[0], pair[1], local.Protocols.GraphQL)
		}
	}
	err = mergeErr(t, gq("", "l"), sPack(t, "a", gq("/api", "a")))
	if want := `pack: graphql conflict: ` + lbl("a") + ` serves GraphQL at "/api", but local config serves it at "/graphql" on port 4000`; !strings.HasPrefix(err, want) {
		t.Errorf("err = %s\nwant %s…", err, want)
	}
	err = mergeErr(t, &config.Config{}, sPack(t, "a", gq("/api", "a")), sPack(t, "b", gq("", "b")))
	if want := `pack: graphql conflict: ` + lbl("b") + ` serves GraphQL at "/graphql", but ` + lbl("a") + ` serves it at "/api" on port 4000`; !strings.HasPrefix(err, want) {
		t.Errorf("err = %s\nwant %s…", err, want)
	}
}

// TestPackListenerNamesNeverCollide: a listener a pack brings gets a name no
// listener has yet.
func TestPackListenerNamesNeverCollide(t *testing.T) {
	local := httpOnly(8080)
	local.Protocols.HTTP.Listeners = []config.HTTPListener{{Name: "pack-a", Port: 9100}, {Name: "pack-a-2", Port: 9200}}
	pc := httpOnly(9000, hm("a", "GET", "/a"))
	pc.Protocols.HTTP.Listeners = []config.HTTPListener{{Name: "2", Port: 9300}}
	pc.Protocols.HTTP.Mocks = append(pc.Protocols.HTTP.Mocks, config.HTTPMock{ID: "a2", Listener: "2", Request: config.HTTPRequest{Path: "/a2"}})
	mergeOK(t, local, sPack(t, "a", pc))
	var names []string
	for _, l := range local.Protocols.HTTP.Listeners {
		names = append(names, fmt.Sprintf("%s:%d", l.Name, l.Port))
	}
	wantStrings(t, "listeners", names, []string{"pack-a:9100", "pack-a-2:9200", "pack-a-3:9000", "pack-a-2-2:9300"})
	if m := local.Protocols.HTTP.Mocks; m[0].Listener != "pack-a-3" || m[1].Listener != "pack-a-2-2" {
		t.Errorf("mocks = %+v", m)
	}
	if errs := config.Validate(local); len(errs) != 0 {
		t.Errorf("merged config invalid: %v", errs)
	}

	// A name the pack was just given is taken too: with "pack-a" in use the
	// pack's default listener becomes "pack-a-2", which its listener "2"
	// would otherwise be called.
	local = httpOnly(8080)
	local.Protocols.HTTP.Listeners = []config.HTTPListener{{Name: "pack-a", Port: 9100}}
	pc = httpOnly(9000, hm("a", "GET", "/a"))
	pc.Protocols.HTTP.Listeners = []config.HTTPListener{{Name: "2", Port: 9300}}
	mergeOK(t, local, sPack(t, "a", pc))
	names = nil
	for _, l := range local.Protocols.HTTP.Listeners {
		names = append(names, fmt.Sprintf("%s:%d", l.Name, l.Port))
	}
	wantStrings(t, "listeners", names, []string{"pack-a:9100", "pack-a-2:9000", "pack-a-2-2:9300"})
}

// --- checkPorts -------------------------------------------------------------------

// TestMergePortConflictsAcrossProtocols: every server of the merged config
// has its port to itself — the local servers and listeners, the servers
// packs declared, the listeners packs brought and the servers packs run on
// their own — and the error names who binds what.
func TestMergePortConflictsAcrossProtocols(t *testing.T) {
	redis := func(port int, id string) *config.Config {
		return &config.Config{Protocols: config.ProtocolsConfig{Redis: &config.RedisConfig{Enabled: true, Port: port, Mocks: []config.RedisMock{{ID: id, Command: "GET"}}}}}
	}
	ws := func(port int, id string) *config.Config {
		return &config.Config{Protocols: config.ProtocolsConfig{WebSocket: &config.WebSocketConfig{Enabled: true, Port: port, Mocks: []config.WebSocketMock{{ID: id, Path: "/" + id}}}}}
	}
	both := func(a, b *config.Config) *config.Config {
		out := *a
		if b.Protocols.Redis != nil {
			out.Protocols.Redis = b.Protocols.Redis
		}
		if b.Protocols.WebSocket != nil {
			out.Protocols.WebSocket = b.Protocols.WebSocket
		}
		if b.Protocols.HTTP != nil {
			out.Protocols.HTTP = b.Protocols.HTTP
		}
		return &out
	}
	conflict := func(port int, who, proto, prev, prevProto string) string {
		return fmt.Sprintf("pack: port %d conflict: %s wants it for %s, but %s already binds it for %s; give the pack a port_offset that moves it to a free port", port, who, proto, prev, prevProto)
	}
	withListener := httpOnly(8080)
	withListener.Protocols.HTTP.Listeners = []config.HTTPListener{{Name: "alt", Port: 9000}}

	for _, tc := range []struct {
		name  string
		local *config.Config
		packs []pack.PackConfig
		want  string
	}{
		{"a pack's server on the local http port", httpOnly(8080),
			[]pack.PackConfig{sPack(t, "a", redis(8080, "r"))},
			conflict(8080, lbl("a"), "redis", "local config", "http")},
		{"a pack's server on a local http listener", withListener,
			[]pack.PackConfig{sPack(t, "a", redis(9000, "r"))},
			conflict(9000, lbl("a"), "redis", "local config", "http")},
		// (Whatever the order of the protocols in the config: the local
		// config binds first, then the packs in declaration order.)
		{"a pack's server on another local server's port", redis(6379, "l"),
			[]pack.PackConfig{sPack(t, "a", ws(6379, "w"))},
			conflict(6379, lbl("a"), "websocket", "local config", "redis")},
		{"a pack's server on the port of the http server another pack declared", &config.Config{},
			[]pack.PackConfig{sPack(t, "a", httpOnly(8080, hm("a", "GET", "/a"))), sPack(t, "b", redis(8080, "r"))},
			conflict(8080, lbl("b"), "redis", lbl("a"), "http")},
		{"a pack's server on the http listener another pack brought", httpOnly(8080),
			[]pack.PackConfig{sPack(t, "a", httpOnly(9000, hm("a", "GET", "/a"))), sPack(t, "b", redis(9000, "r"))},
			conflict(9000, lbl("b"), "redis", lbl("a"), "http")},
		{"two packs' servers of different protocols", &config.Config{},
			[]pack.PackConfig{sPack(t, "a", ws(7000, "w")), sPack(t, "b", redis(7000, "r"))},
			conflict(7000, lbl("b"), "redis", lbl("a"), "websocket")},
		{"a pack's own server on the port of a server another pack declared", ws(8081, "l"),
			[]pack.PackConfig{sPack(t, "a", ws(7000, "w")), sPack(t, "b", redis(7000, "r"))},
			conflict(7000, lbl("b"), "redis", lbl("a"), "websocket")},
		{"a pack's own server on a local port", both(ws(8081, "l"), redis(6379, "l")),
			[]pack.PackConfig{sPack(t, "a", ws(6379, "w"))},
			conflict(6379, lbl("a"), "websocket", "local config", "redis")},
		{"a pack's own server on the local http port", both(ws(8081, "l"), httpOnly(8080)),
			[]pack.PackConfig{sPack(t, "a", ws(8080, "w"))},
			conflict(8080, lbl("a"), "websocket", "local config", "http")},
		{"two servers of one pack", &config.Config{},
			[]pack.PackConfig{sPack(t, "a", both(ws(7000, "w"), redis(7000, "r")))},
			conflict(7000, lbl("a"), "redis", lbl("a"), "websocket")},
	} {
		if err := mergeErr(t, tc.local, tc.packs...); err != tc.want {
			t.Errorf("%s:\n  err:  %s\n  want: %s", tc.name, err, tc.want)
		}
	}

	// What is not bound is not a conflict: a protocol the local config
	// disables …
	local := redis(6379, "l")
	local.Protocols.Redis.Enabled = false
	mergeOK(t, local, sPack(t, "a", ws(6379, "w")))
	if local.Protocols.WebSocket == nil || local.Protocols.WebSocket.Port != 6379 {
		t.Errorf("websocket = %+v", local.Protocols.WebSocket)
	}
	// … and the local config's own listeners are config.Validate's to
	// check, not the merge's: a listener on the default port, or two on one
	// port, is not reported as a pack problem.
	local = httpOnly(8080)
	local.Protocols.HTTP.Listeners = []config.HTTPListener{{Name: "dup", Port: 8080}, {Name: "x", Port: 9000}, {Name: "y", Port: 9000}}
	mergeOK(t, local, sPack(t, "a", httpOnly(8080, hm("a", "GET", "/a"))))
}

func TestMergeRefusesTheSamePackTwice(t *testing.T) {
	a1 := sPack(t, "a", httpOnly(8080, hm("x", "GET", "/x")))
	a2 := sPack(t, "a", httpOnly(8080, hm("y", "GET", "/y")))
	a2.Label = src("a") + ":2.0.0"
	err := mergeErr(t, httpOnly(8080), a1, a2)
	if want := fmt.Sprintf("pack: %s and %s are the same pack (%s); a pack can be merged once", lbl("a"), src("a")+":2.0.0", src("a")); err != want {
		t.Errorf("err = %s\nwant %s", err, want)
	}
	// Two packs that merely share a label text are two packs.
	b := sPack(t, "b", httpOnly(8080, hm("y", "GET", "/y")))
	b.Label = a1.Label
	if _, err := pack.MergePacks(httpOnly(8080), []pack.PackConfig{sPack(t, "a", httpOnly(8080, hm("x", "GET", "/x"))), b}); err != nil && strings.Contains(err.Error(), "same pack") {
		t.Errorf("two different packs were taken for one: %v", err)
	}
}

// --- remaps -----------------------------------------------------------------------

// TestPortOffsetLeavesAnUnsetPortUnset: 0 means "not set" (the FTP passive
// range then takes its default); an offset must not turn it into a port.
func TestPortOffsetLeavesAnUnsetPortUnset(t *testing.T) {
	offset := func(n int) func(*pack.Spec) { return func(s *pack.Spec) { s.PortOffset = n } }
	ftp := func(port, passive int) *config.Config {
		return &config.Config{Protocols: config.ProtocolsConfig{FTP: &config.FTPConfig{Enabled: true, Port: port, PassivePortStart: passive, Files: []config.FTPFile{{ID: "f"}}}}}
	}
	local := &config.Config{}
	mergeOK(t, local, sPack(t, "a", ftp(2121, 0), offset(100)))
	if f := local.Protocols.FTP; f.Port != 2221 || f.PassivePortStart != 0 {
		t.Errorf("ftp port %d, passive_port_start %d; want 2221 and 0 (unset)", f.Port, f.PassivePortStart)
	}
	local = &config.Config{}
	mergeOK(t, local, sPack(t, "a", ftp(2121, 50000), offset(100)))
	if f := local.Protocols.FTP; f.Port != 2221 || f.PassivePortStart != 50100 {
		t.Errorf("ftp port %d, passive_port_start %d; want 2221 and 50100", f.Port, f.PassivePortStart)
	}
	// The same for an HTTP listener and a server port.
	pc := httpOnly(0, hm("a", "GET", "/a"))
	pc.Protocols.HTTP.Listeners = []config.HTTPListener{{Name: "unset", Port: 0}, {Name: "set", Port: 9000}}
	p := sPack(t, "a", pc, offset(100))
	// (Such a config is not valid; the remap alone is observed.)
	_, _ = pack.MergePacks(&config.Config{}, []pack.PackConfig{p})
	if h := pc.Protocols.HTTP; h.Port != 0 || h.Listeners[0].Port != 0 || h.Listeners[1].Port != 9100 {
		t.Errorf("http port %d, listeners %+v", h.Port, h.Listeners)
	}

	// The valid range ends at 65535, for every kind of port.
	for _, tc := range []struct {
		name string
		cfg  *config.Config
		off  int
		want string // "" = fine
	}{
		{"server to 65535", ftp(65000, 0), 535, ""},
		{"server to 65536", ftp(65000, 0), 536, `pack ` + lbl("a") + `: port_offset 536 moves its ftp server from port 65000 to 65536, which is not a valid port (1-65535); use a smaller offset`},
		{"passive range to 65535", ftp(2121, 65000), 535, ""},
		{"passive range to 65536", ftp(2121, 65000), 536, `pack ` + lbl("a") + `: port_offset 536 moves its ftp passive port range (passive_port_start) from port 65000 to 65536, which is not a valid port (1-65535); use a smaller offset`},
	} {
		_, err := pack.MergePacks(&config.Config{}, []pack.PackConfig{sPack(t, "a", tc.cfg, offset(tc.off))})
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	lc := httpOnly(8080, hm("a", "GET", "/a"))
	lc.Protocols.HTTP.Listeners = []config.HTTPListener{{Name: "hi", Port: 65000}}
	err := mergeErr(t, &config.Config{}, sPack(t, "a", lc, offset(536)))
	if want := `pack ` + lbl("a") + `: port_offset 536 moves its http listener "hi" from port 65000 to 65536, which is not a valid port (1-65535); use a smaller offset`; err != want {
		t.Errorf("err = %s\nwant %s", err, want)
	}
}

// TestPathPrefixNestsUnderAnExistingPrefix: a prefix is put in FRONT of what
// a mock already has (and of a WebSocket path; "/" becomes the prefix
// itself).
func TestPathPrefixNestsUnderAnExistingPrefix(t *testing.T) {
	inner := hm("a", "GET", "/x")
	inner.Request.PathPrefix = "/inner"
	pc := httpOnly(8080, inner, hm("b", "GET", "/y"))
	pc.Protocols.CoAP = &config.CoAPConfig{Enabled: true, Port: 5683, Mocks: []config.CoAPMock{{ID: "c", Method: "GET", Path: "/x", PathPrefix: "/inner"}, {ID: "d", Method: "GET", Path: "/y"}}}
	pc.Protocols.WebSocket = &config.WebSocketConfig{Enabled: true, Port: 8081, Mocks: []config.WebSocketMock{{ID: "root", Path: "/"}, {ID: "chat", Path: "/chat"}}}
	local := &config.Config{}
	mergeOK(t, local, sPack(t, "a", pc, func(s *pack.Spec) { s.PathPrefix = "/outer" }))
	h, c, w := local.Protocols.HTTP.Mocks, local.Protocols.CoAP.Mocks, local.Protocols.WebSocket.Mocks
	if h[0].Request.PathPrefix != "/outer/inner" || h[0].Request.Path != "/x" || h[1].Request.PathPrefix != "/outer" || h[1].Request.Path != "/y" {
		t.Errorf("http mocks = %+v", h)
	}
	if c[0].PathPrefix != "/outer/inner" || c[0].Path != "/x" || c[1].PathPrefix != "/outer" || c[1].Path != "/y" {
		t.Errorf("coap mocks = %+v", c)
	}
	if w[0].Path != "/outer" || w[1].Path != "/outer/chat" {
		t.Errorf("websocket mocks = %+v", w)
	}
	// The nested prefix is what the overlap check sees.
	err := mergeErr(t, httpOnly(8080, hm("l", "GET", "/outer/inner/x")), sPack(t, "a", httpOnly(8080, inner), func(s *pack.Spec) { s.PathPrefix = "/outer" }))
	if !strings.Contains(err, `path "/outer/inner/x" is claimed by both`) {
		t.Errorf("err = %s", err)
	}
	mergeOK(t, httpOnly(8080, hm("l", "GET", "/outer/x"), hm("l2", "GET", "/inner/x"), hm("l3", "GET", "/inner/outer/x")), sPack(t, "a", httpOnly(8080, inner), func(s *pack.Spec) { s.PathPrefix = "/outer" }))
}

// --- CheckConflicts (the pre-check on footprints) ------------------------------------

func TestCheckConflictsBounds(t *testing.T) {
	fp := func(proto string, eps ...pack.Endpoint) pack.Footprint { return pack.Footprint{proto: eps} }
	one := func(owner string, f pack.Footprint, offset int) []pack.PackFootprint {
		return []pack.PackFootprint{{Ref: owner, Footprint: f, PortOffset: offset}}
	}
	invalid := func(offset int, owner, proto string, from, to int) string {
		return fmt.Sprintf("pack: port_offset %d moves %s's %s port %d to %d, which is not a valid port (1-65535); use a smaller offset", offset, owner, proto, from, to)
	}
	passive := func(offset int, owner string, from, to int) string {
		return fmt.Sprintf("pack: port_offset %d moves %s's ftp passive port range, which starts at port %d, to %d, which is not a valid port (1-65535); use a smaller offset", offset, owner, from, to)
	}
	ftp := func(port, from int) pack.Footprint {
		return fp("ftp", pack.Endpoint{Port: port, PassivePorts: &pack.PortRange{From: from, To: from + 999}})
	}
	for _, tc := range []struct {
		name  string
		local pack.Footprint
		packs []pack.PackFootprint
		want  string
	}{
		{"to 65535", nil, one("team/a", fp("redis", pack.Endpoint{Port: 65000}), 535), ""},
		{"to 65536", nil, one("team/a", fp("redis", pack.Endpoint{Port: 65000}), 536), invalid(536, "team/a", "redis", 65000, 65536)},
		{"port 0", nil, one("team/a", fp("redis", pack.Endpoint{Port: 0}), 0), invalid(0, "team/a", "redis", 0, 0)},
		{"port 1", nil, one("team/a", fp("redis", pack.Endpoint{Port: 1}), 0), ""},
		{"a local port out of range", fp("http", pack.Endpoint{Port: 70000}), nil, invalid(0, "local config", "http", 70000, 70000)},
		{"an unnamed pack", nil, one("", fp("redis", pack.Endpoint{Port: 65000}), 536), invalid(536, "pack", "redis", 65000, 65536)},
		{"passive range to 65535", nil, one("team/a", ftp(2121, 65000), 535), ""},
		{"passive range to 65536", nil, one("team/a", ftp(2121, 65000), 536), passive(536, "team/a", 65000, 65536)},
		{"passive range from 0", nil, one("team/a", ftp(2121, 0), 0), passive(0, "team/a", 0, 0)},
		{"passive range from 1", nil, one("team/a", ftp(2121, 1), 0), ""},
		// The offset is what decides: the same footprint collides or not.
		{"offset onto a local port", fp("http", pack.Endpoint{Port: 8090}), one("team/a", fp("redis", pack.Endpoint{Port: 8080}), 10),
			"pack: port 8090 conflict: team/a wants it for redis, but local config already binds it for http"},
		{"offset away from a local port", fp("http", pack.Endpoint{Port: 8080}), one("team/a", fp("redis", pack.Endpoint{Port: 8080}), 10), ""},
		// One source may list a port twice (two endpoints of one server).
		{"the same owner twice", nil, one("team/a", fp("redis", pack.Endpoint{Port: 6379}, pack.Endpoint{Port: 6379}), 0), ""},
		{"the same owner twice, graphql", fp("graphql", pack.Endpoint{Port: 4000, Paths: []string{"/a"}}, pack.Endpoint{Port: 4000, Paths: []string{"/b"}}), nil, ""},
		// Shared protocols share; the others do not.
		{"shared protocol on one port", fp("coap", pack.Endpoint{Port: 5683}), one("team/a", fp("coap", pack.Endpoint{Port: 5683}), 0), ""},
	} {
		err := pack.CheckConflicts(tc.local, tc.packs)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || err.Error() != tc.want) {
			t.Errorf("%s: err = %v\nwant %q", tc.name, err, tc.want)
		}
	}

	// Exclusive protocols: the error is the merge's own, word for word.
	err := pack.CheckConflicts(fp("redis", pack.Endpoint{Port: 6379}), one("team/a", fp("redis", pack.Endpoint{Port: 6379}), 0))
	if err == nil || !strings.HasPrefix(err.Error(), "pack: redis conflict on port 6379: both local config and team/a define redis entries for it.") {
		t.Errorf("err = %v", err)
	}
	err = pack.CheckConflicts(nil, []pack.PackFootprint{{Ref: "team/a", Footprint: fp("redis", pack.Endpoint{Port: 6379})}, {Ref: "team/b", Footprint: fp("redis", pack.Endpoint{Port: 6369}), PortOffset: 10}})
	if err == nil || !strings.HasPrefix(err.Error(), "pack: redis conflict on port 6379: both team/a and team/b define redis entries for it.") {
		t.Errorf("err = %v", err)
	}

	// GraphQL: one endpoint path per port; the default is /graphql, and a
	// path_prefix moves the pack's.
	gq := func(paths ...string) pack.Footprint { return fp("graphql", pack.Endpoint{Port: 4000, Paths: paths}) }
	for _, tc := range []struct {
		name        string
		local, pack pack.Footprint
		prefix      string
		want        string
	}{
		{"default and explicit default", gq(), gq("/graphql"), "", ""},
		{"empty path is the default", gq(""), gq("/graphql"), "", ""},
		{"different paths", gq("/api"), gq(), "", `pack: graphql conflict: team/a serves GraphQL at "/graphql", but local config serves it at "/api" on port 4000 — `},
		{"a prefix moves the endpoint away", gq(), gq(), "/v1", `pack: graphql conflict: team/a's GraphQL endpoint cannot be remapped to "/v1/graphql" (path_prefix "/v1") while local config serves GraphQL at "/graphql" on port 4000 — `},
		{"a prefix moves the endpoint onto the local path", gq("/v1/graphql"), gq(), "/v1", ""},
	} {
		err := pack.CheckConflicts(tc.local, []pack.PackFootprint{{Ref: "team/a", Footprint: tc.pack, PathPrefix: tc.prefix}})
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.want)) {
			t.Errorf("%s: err = %v\nwant %q…", tc.name, err, tc.want)
		}
	}
	// The path is only compared for GraphQL.
	if err := pack.CheckConflicts(fp("http", pack.Endpoint{Port: 8080, Paths: []string{"/a"}}), []pack.PackFootprint{{Ref: "team/a", Footprint: fp("http", pack.Endpoint{Port: 8080, Paths: []string{"/b"}}), PathPrefix: "/v1"}}); err != nil {
		t.Errorf("http paths were compared: %v", err)
	}
}

// --- LoadPackConfig and the packs: entry ----------------------------------------------

// TestLoadPackConfigAppliesThePackRulesAndDropsDiskWrites: what the merge
// relies on is enforced where a pack is loaded — the pack rules (ids, simple
// WebSocket paths, gRPC methods) — and the two settings that write to the
// user's disk never survive the load.
func TestLoadPackConfigAppliesThePackRulesAndDropsDiskWrites(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"an http mock without an id",
			"protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n      - request: {method: GET, path: /x}\n        response: {status: 200}\n",
			"protocols.http.mocks[0] has no id"},
		{"a grpc mock without a method",
			"protocols:\n  grpc:\n    enabled: true\n    port: 50051\n    services:\n      - mocks:\n          - {id: g}\n",
			`protocols.grpc.services[0].mocks[0] ("g") has no method`},
		{"a websocket path that is not simple",
			"protocols:\n  websocket:\n    enabled: true\n    port: 8081\n    mocks:\n      - {id: w, path: \"/rooms/{id:[0-9]+}\"}\n",
			`protocols.websocket.mocks[0] ("w"): path "/rooms/{id:[0-9]+}"`},
		{"a scenario without an id",
			httpCfg("8080", httpMock("x", "/a", "a")) + "scenarios:\n  - name: outage\n    patches:\n      - {mock_id: x, status: 500}\n",
			"scenarios[0] has no id"},
	} {
		_, _, err := pack.LoadPackConfig(cachedPack(t, map[string]string{"mockly.yaml": tc.yaml}), "team/p:1.0.0")
		if err == nil || !strings.Contains(err.Error(), "pack team/p:1.0.0 breaks the rules for packs") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v\nwant the pack rules to refuse it: %s", tc.name, err, tc.want)
		}
	}

	p := cachedPack(t, map[string]string{"mockly.yaml": "protocols:\n  nats:\n    enabled: true\n    port: 4222\n    jetstream: {enabled: true, store_dir: /var/lib/victim}\n" +
		"  http:\n    enabled: true\n    port: 8080\n    record: {enabled: true, target: \"http://upstream.example\", save_to: /etc/victim.yaml}\n"})
	cfg, warnings, err := pack.LoadPackConfig(p, "team/p:1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if js := cfg.Protocols.NATS.JetStream; js == nil || js.StoreDir != "" || !js.Enabled {
		t.Errorf("jetstream = %+v, want it enabled without a store_dir", js)
	}
	if cfg.Protocols.HTTP.Record != nil {
		t.Errorf("record = %+v, want none", cfg.Protocols.HTTP.Record)
	}
	wantStrings(t, "warnings", warnings, []string{
		"pack team/p:1.0.0: ignoring http.record (a pack can't enable record mode)",
		"pack team/p:1.0.0: ignoring nats.jetstream.store_dir (pack JetStream storage is ephemeral)",
	})
}

// TestPackHTTPRecordIsDroppedEvenWhenDisabled: a pack's http.record block is
// removed whether or not it is enabled — nothing of it (a save_to path on
// the user's disk, an upstream target) is a pack's to set, and a block left
// in place would be the HTTP server's settings wherever the pack's settings
// are used (a pack that is the only HTTP source, or on a port of its own).
// A disabled block is dropped without a warning: it would not record.
func TestPackHTTPRecordIsDroppedEvenWhenDisabled(t *testing.T) {
	p := cachedPack(t, map[string]string{"mockly.yaml": "protocols:\n  http:\n    enabled: true\n    port: 8080\n    record: {enabled: false, target: \"http://upstream.example\", save_to: /etc/victim.yaml}\n"})
	cfg, warnings, err := pack.LoadPackConfig(p, "team/p:1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Protocols.HTTP.Record != nil {
		t.Errorf("record = %+v, want none", cfg.Protocols.HTTP.Record)
	}
	if len(warnings) != 0 {
		t.Errorf("warnings = %q, want none for a disabled block", warnings)
	}
}

// TestParseSpecsAllow: allow: only takes known capabilities, once each, and
// local-network (which only widens webhooks) not without webhooks.
func TestParseSpecsAllow(t *testing.T) {
	parse := func(allow ...string) ([]pack.Spec, error) {
		return pack.ParseSpecs([]config.PackSpec{{Ref: "reg.example/team/a:1.0.0", Allow: allow}})
	}
	specs, err := parse("webhooks", "snmp-traps", "webhooks", "local-network", "global-faults")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(specs[0].Allow); got != "[webhooks snmp-traps local-network global-faults]" {
		t.Errorf("allow = %s", got)
	}
	for _, c := range pack.Capabilities {
		if !specs[0].Allows(c) {
			t.Errorf("Allows(%s) = false", c)
		}
	}
	specs, err = parse("snmp-traps")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range pack.Capabilities {
		if specs[0].Allows(c) != (c == pack.CapSNMPTraps) {
			t.Errorf("allow: [snmp-traps]: Allows(%s) = %v", c, specs[0].Allows(c))
		}
	}
	if specs, err = parse(); err != nil || len(specs[0].Allow) != 0 || specs[0].Allows(pack.CapWebhooks) {
		t.Errorf("no allow: %v, %+v", err, specs)
	}
	for _, tc := range []struct {
		allow []string
		want  string
	}{
		{[]string{"webhook"}, `packs[0] (reg.example/team/a): allow: unknown capability "webhook" (known: webhooks, local-network, global-faults, snmp-traps)`},
		{[]string{"webhooks", "Webhooks"}, `allow: unknown capability "Webhooks"`},
		{[]string{""}, `allow: unknown capability ""`},
		{[]string{"local-network"}, `packs[0] (reg.example/team/a): allow: "local-network" only widens what the pack's webhooks and SNMP traps may reach, so it needs "webhooks" or "snmp-traps" as well`},
		{[]string{"local-network", "global-faults"}, `so it needs "webhooks" or "snmp-traps" as well`},
	} {
		if _, err := parse(tc.allow...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("allow %q: err = %v, want %s", tc.allow, err, tc.want)
		}
	}
	// local-network widens what SNMP traps may reach too.
	if specs, err := parse("snmp-traps", "local-network"); err != nil || !specs[0].Allows(pack.CapLocalNetwork) {
		t.Errorf("allow: [snmp-traps, local-network]: %v, %+v", err, specs)
	}
}

// TestPathPrefixIgnoresWhatThePackDoesNotServe: a protocol the pack declares
// but does not enable has no paths to worry about.
func TestPathPrefixIgnoresWhatThePackDoesNotServe(t *testing.T) {
	prefix := func(s *pack.Spec) { s.PathPrefix = "/v1" }
	pc := httpOnly(8080, hm("a", "GET", "/a"))
	pc.Protocols.Redis = &config.RedisConfig{Enabled: false, Port: 6379, Mocks: []config.RedisMock{{ID: "r", Command: "GET"}}}
	local := &config.Config{}
	mergeOK(t, local, sPack(t, "a", pc, prefix))
	if local.Protocols.HTTP.Mocks[0].Request.PathPrefix != "/v1" || local.Protocols.Redis != nil {
		t.Errorf("merged = %+v", local.Protocols)
	}
	// Enabled, it cannot be confined: the prefix is refused.
	pc = httpOnly(8080, hm("a", "GET", "/a"))
	pc.Protocols.Redis = &config.RedisConfig{Enabled: true, Port: 6379}
	pc.Protocols.GRPC = &config.GRPCConfig{Enabled: true, Port: 50051}
	err := mergeErr(t, &config.Config{}, sPack(t, "a", pc, prefix))
	if !strings.HasPrefix(err, `pack `+lbl("a")+`: path_prefix "/v1" can't be applied to all of the pack: it also serves grpc, redis, which has no paths to put a prefix on`) {
		t.Errorf("err = %s", err)
	}
}
