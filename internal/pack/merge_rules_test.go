package pack_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

// methodMock is an HTTP mock with a method, for several mocks on one path.
func methodMock(id, method, path string) string {
	return "      - id: " + id + "\n        request: {method: " + method + ", path: " + path + "}\n        response: {status: 200, body: " + id + "}\n"
}

func mustMerge(t *testing.T, local *config.Config, packs ...pack.PackConfig) []string {
	t.Helper()
	warnings, err := pack.MergePacks(local, packs)
	if err != nil {
		t.Fatalf("MergePacks: %v", err)
	}
	if errs := config.Validate(local); len(errs) > 0 {
		t.Fatalf("merged config invalid: %v", errs)
	}
	return warnings
}

func wantMergeError(t *testing.T, local *config.Config, packs []pack.PackConfig, want ...string) {
	t.Helper()
	_, err := pack.MergePacks(local, packs)
	if err == nil {
		t.Fatalf("MergePacks succeeded, want an error mentioning %q", want)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("err = %v, want it to mention %q", err, w)
		}
	}
}

func hasWarning(warnings []string, parts ...string) bool {
	for _, w := range warnings {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(w, p)
		}
		if all {
			return true
		}
	}
	return false
}

// TestMergeOverrideIsNotASurfaceConflict is the regression test for "local
// wins on id" being unusable: overriding a pack's mock means defining the
// same id — usually for the same path, on the same port — which the conflict
// check used to reject before the merge could apply the id rule.
func TestMergeOverrideIsNotASurfaceConflict(t *testing.T) {
	// The pack serves two mocks on /pay; the local config overrides one.
	local := cfgYAML(t, httpCfg("8080", methodMock("pay", "GET", "/pay"), methodMock("local-only", "GET", "/local")))
	p := packCfg(t, "payments", httpCfg("8080", methodMock("pay", "GET", "/pay"), methodMock("pay-create", "POST", "/pay")))
	warnings := mustMerge(t, local, p)

	m := mocksByID(local)
	if len(m) != 3 || m["pay"].Response.Body.Literal != "pay" || m["pay"].Listener != "" {
		t.Fatalf("mocks = %+v", local.Protocols.HTTP.Mocks)
	}
	if _, ok := m["pay-create"]; !ok {
		t.Fatalf("the pack's other mock on /pay was lost: %+v", local.Protocols.HTTP.Mocks)
	}
	if !hasWarning(warnings, `"pay"`, "local config", "team/payments:1.0.0") {
		t.Errorf("warnings = %v, want the local override of pay reported", warnings)
	}

	// The same between two packs: the later one's mock replaces the earlier's.
	a := packCfg(t, "a", httpCfg("8080", methodMock("pay", "GET", "/pay"), methodMock("a-create", "POST", "/pay")))
	b := packCfg(t, "b", httpCfg("8080", methodMock("pay", "GET", "/pay")))
	local = cfgYAML(t, httpCfg("8080"))
	warnings = mustMerge(t, local, a, b)
	if len(local.Protocols.HTTP.Mocks) != 2 || !hasWarning(warnings, `"pay"`, "team/b:1.0.0", "team/a:1.0.0") {
		t.Fatalf("mocks = %+v warnings = %v", local.Protocols.HTTP.Mocks, warnings)
	}
}

// TestMergeSurfaceConflicts: mocks that are NOT overrides of one another and
// claim the same surface on the same port are a hard error, for each
// protocol that routes by path/method/operation.
func TestMergeSurfaceConflicts(t *testing.T) {
	grpc := func(id, method string) string {
		return "protocols:\n  grpc:\n    enabled: true\n    port: 50051\n    services:\n      - mocks:\n          - {id: " + id + ", method: " + method + "}\n"
	}
	ws := func(id, path string) string {
		return "protocols:\n  websocket:\n    enabled: true\n    port: 8081\n    mocks:\n      - {id: " + id + ", path: " + path + "}\n"
	}
	gql := func(id, op string) string {
		return "protocols:\n  graphql:\n    enabled: true\n    port: 4000\n    mocks:\n      - {id: " + id + ", operation_type: query, operation_name: " + op + "}\n"
	}
	for name, tc := range map[string]struct {
		local string
		packs []string
		want  []string // nil: no conflict
	}{
		"http: local and pack, different ids": {
			httpCfg("8080", methodMock("mine", "GET", "/pay")), []string{httpCfg("8080", methodMock("theirs", "POST", "/pay"))},
			[]string{"http conflict on port 8080", `"/pay"`, "local config", `"mine"`, "team/p0:1.0.0", `"theirs"`, "path_prefix"},
		},
		"http: two packs, different ids": {
			"", []string{httpCfg("8080", methodMock("a", "GET", "/pay")), httpCfg("8080", methodMock("b", "GET", "/pay"))},
			[]string{`"/pay"`, "team/p0:1.0.0", "team/p1:1.0.0"},
		},
		"http: same path on different ports": {
			httpCfg("8080", methodMock("mine", "GET", "/pay")), []string{httpCfg("9000", methodMock("theirs", "GET", "/pay"))}, nil,
		},
		"http: different paths": {
			httpCfg("8080", methodMock("mine", "GET", "/pay")), []string{httpCfg("8080", methodMock("theirs", "GET", "/refund"))}, nil,
		},
		"http: a local override moved onto another pack's path": {
			httpCfg("8080", methodMock("pay", "GET", "/refund")),
			[]string{httpCfg("8080", methodMock("pay", "GET", "/pay")), httpCfg("8080", methodMock("refund", "GET", "/refund"))},
			[]string{`"/refund"`, "local config", "team/p1:1.0.0"},
		},
		"http: two match-all mocks": {
			httpCfg("8080", methodMock("mine", "GET", `""`)), []string{httpCfg("8080", methodMock("theirs", "GET", `"*"`))},
			[]string{"http conflict on port 8080", "local config", "team/p0:1.0.0"},
		},
		"websocket: different ids": {ws("mine", "/ws"), []string{ws("theirs", "/ws")}, []string{"websocket conflict on port 8081", `"/ws"`}},
		"websocket: same id":       {ws("chat", "/ws"), []string{ws("chat", "/ws")}, nil},
		"grpc: different ids": {
			grpc("mine", "/pay.v1.Pay/Charge"), []string{grpc("theirs", "/pay.v1.Pay/Charge")},
			[]string{"grpc conflict on port 50051", `"/pay.v1.Pay/Charge"`},
		},
		"grpc: same id": {grpc("charge", "/pay.v1.Pay/Charge"), []string{grpc("charge", "/pay.v1.Pay/Charge")}, nil},
		"graphql: different ids": {
			gql("mine", "GetUser"), []string{gql("theirs", "GetUser")},
			[]string{"graphql conflict on port 4000", `"query GetUser"`},
		},
		"graphql: same id":              {gql("user", "GetUser"), []string{gql("user", "GetUser")}, nil},
		"graphql: different operations": {gql("mine", "GetUser"), []string{gql("theirs", "GetOrder")}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			local := cfgYAML(t, tc.local)
			var packs []pack.PackConfig
			for i, y := range tc.packs {
				packs = append(packs, packCfg(t, "p"+string(rune('0'+i)), y))
			}
			if tc.want == nil {
				mustMerge(t, local, packs...)
				return
			}
			wantMergeError(t, local, packs, tc.want...)
		})
	}
}

// TestMergeLocalOverrideReplacesPackMockInPlace is the regression test for a
// local override of a mock on a pack's own listener: the pack's mock was
// dropped and the local one stayed on the default port, so the route silently
// vanished from the pack's port.
func TestMergeLocalOverrideReplacesPackMockInPlace(t *testing.T) {
	local := cfgYAML(t, httpCfg("8080", methodMock("pay", "GET", "/pay"), methodMock("local-only", "GET", "/local")))
	p := packCfg(t, "payments", httpCfg("9000", methodMock("pay", "GET", "/pay"), methodMock("refund", "GET", "/refund")))
	warnings := mustMerge(t, local, p)

	m := mocksByID(local)
	if m["pay"].Listener != "pack-payments" || m["pay"].Response.Body.Literal != "pay" {
		t.Fatalf("pay = %+v, want the local definition served on the pack's listener", m["pay"])
	}
	if m["refund"].Listener != "pack-payments" || m["local-only"].Listener != "" {
		t.Fatalf("mocks = %+v", local.Protocols.HTTP.Mocks)
	}
	if !hasWarning(warnings, `"pay"`, "9000") || !hasWarning(warnings, `"pay"`, "overrides", "team/payments:1.0.0") {
		t.Errorf("warnings = %v, want the override and where it is served", warnings)
	}

	// A local mock that names a listener stays on it.
	local = cfgYAML(t, "protocols:\n  http:\n    enabled: true\n    port: 8080\n    listeners:\n      - {name: admin, port: 8081}\n    mocks:\n"+
		"      - id: pay\n        listener: admin\n        request: {method: GET, path: /pay}\n        response: {status: 200}\n")
	p = packCfg(t, "payments", httpCfg("9000", methodMock("pay", "GET", "/pay")))
	mustMerge(t, local, p)
	if got := mocksByID(local)["pay"].Listener; got != "admin" {
		t.Fatalf("pay listener = %q, want the one the local mock names", got)
	}

	// With two packs, the local mock stands in for the one that would have
	// been served: the later pack's.
	local = cfgYAML(t, httpCfg("8080", methodMock("pay", "GET", "/pay")))
	a := packCfg(t, "a", httpCfg("9000", methodMock("pay", "GET", "/pay")))
	b := packCfg(t, "b", httpCfg("9100", methodMock("pay", "GET", "/pay")))
	mustMerge(t, local, a, b)
	if got := mocksByID(local)["pay"].Listener; got != "pack-b" {
		t.Fatalf("pay listener = %q, want pack-b", got)
	}
}

// TestMergeGraphQLHasOneEndpoint is the regression test for a path_prefix
// that had no effect on GraphQL once another source served it: both mock
// sets ended up on the first source's path.
func TestMergeGraphQLHasOneEndpoint(t *testing.T) {
	gql := func(id, extra string) string {
		return "protocols:\n  graphql:\n    enabled: true\n    port: 4000\n" + extra + "    mocks:\n      - {id: " + id + ", operation_type: query, operation_name: " + id + "}\n"
	}
	prefixed := func(s *pack.Spec) { s.PathPrefix = "/api" }

	// The only GraphQL source: the prefix is real.
	local := cfgYAML(t, httpCfg("8080"))
	mustMerge(t, local, packCfg(t, "a", gql("a", ""), prefixed))
	if got := local.Protocols.GraphQL.Path; got != "/api/graphql" {
		t.Fatalf("path = %q, want /api/graphql", got)
	}

	// Sharing the endpoint works, without a prefix.
	local = cfgYAML(t, gql("mine", ""))
	mustMerge(t, local, packCfg(t, "a", gql("a", "")))
	if len(local.Protocols.GraphQL.Mocks) != 2 {
		t.Fatalf("mocks = %+v", local.Protocols.GraphQL.Mocks)
	}

	// A prefix can't move the pack away from the endpoint others serve.
	wantMergeError(t, cfgYAML(t, gql("mine", "")), []pack.PackConfig{packCfg(t, "a", gql("a", ""), prefixed)},
		"team/a:1.0.0", `"/api/graphql"`, `"/graphql"`, "single GraphQL endpoint")
	wantMergeError(t, cfgYAML(t, httpCfg("8080")), []pack.PackConfig{packCfg(t, "a", gql("a", "")), packCfg(t, "b", gql("b", ""), prefixed)},
		"team/b:1.0.0", "team/a:1.0.0")
	// Nor can two sources simply disagree.
	wantMergeError(t, cfgYAML(t, gql("mine", "")), []pack.PackConfig{packCfg(t, "a", gql("a", "    path: /gql\n"))}, `"/gql"`)
}

// TestMergeSharedPortTLS: a pack landing on a port that already exists gets
// that port's TLS setup. TLS on one side only can't work and is an error; a
// different certificate is a warning.
func TestMergeSharedPortTLS(t *testing.T) {
	https := func(port, tls string, mocks ...string) string {
		return "protocols:\n  http:\n    enabled: true\n    port: " + port + "\n    tls: " + tls + "\n    mocks:\n" + strings.Join(mocks, "")
	}
	plainLocal := func() *config.Config { return cfgYAML(t, httpCfg("8080", httpMock("l", "/l", "l"))) }

	wantMergeError(t, plainLocal(), []pack.PackConfig{packCfg(t, "a", https("8080", "{enabled: true}", httpMock("p", "/p", "p")))},
		"team/a:1.0.0", "port 8080", "with TLS", "local config", "without TLS", "port_offset")
	wantMergeError(t, cfgYAML(t, https("8080", "{enabled: true}", httpMock("l", "/l", "l"))),
		[]pack.PackConfig{packCfg(t, "a", httpCfg("8080", httpMock("p", "/p", "p")))}, "without TLS")

	// On its own port the pack keeps its TLS.
	local := plainLocal()
	mustMerge(t, local, packCfg(t, "a", https("8343", "{enabled: true}", httpMock("p", "/p", "p")), func(s *pack.Spec) { s.PortOffset = 100 }))
	if l := local.Protocols.HTTP.Listeners; len(l) != 1 || l[0].Port != 8443 || l[0].TLS == nil || !l[0].TLS.Enabled {
		t.Fatalf("listeners = %+v", l)
	}

	// An existing listener counts like the default port.
	local = cfgYAML(t, "protocols:\n  http:\n    enabled: true\n    port: 8080\n    listeners:\n      - {name: tls, port: 8443, tls: {enabled: true}}\n    mocks: []\n")
	wantMergeError(t, local, []pack.PackConfig{packCfg(t, "a", httpCfg("8443", httpMock("p", "/p", "p")))}, "port 8443", "without TLS")

	// Both with TLS, set up differently: served, with a warning.
	local = cfgYAML(t, https("8443", "{enabled: true, generate: {common_name: local.test}}", httpMock("l", "/l", "l")))
	warnings := mustMerge(t, local, packCfg(t, "a", https("8443", "{enabled: true, generate: {common_name: pack.test}}", httpMock("p", "/p", "p"))))
	if !hasWarning(warnings, "team/a:1.0.0", "TLS", "ignored") || local.Protocols.HTTP.TLS.Generate.CommonName != "local.test" {
		t.Fatalf("warnings = %v tls = %+v", warnings, local.Protocols.HTTP.TLS)
	}

	// The same rule for a single-server protocol.
	wsCfg := func(tls string) string {
		return "protocols:\n  websocket:\n    enabled: true\n    port: 8081\n" + tls + "    mocks: []\n"
	}
	wantMergeError(t, cfgYAML(t, wsCfg("")), []pack.PackConfig{packCfg(t, "a", wsCfg("    tls: {enabled: true}\n"))}, "websocket", "with TLS")
}

// TestMergeWarnsAboutIgnoredSettings: a protocol's server is configured by
// whoever declares it first; a pack that sets something else is told.
func TestMergeWarnsAboutIgnoredSettings(t *testing.T) {
	smtp := func(domain string) string {
		return "protocols:\n  smtp:\n    enabled: true\n    port: 2525\n    domain: " + domain + "\n"
	}
	warnings := mustMerge(t, cfgYAML(t, smtp("local.test")), packCfg(t, "a", smtp("pack.test")))
	if !hasWarning(warnings, "team/a:1.0.0", "smtp", "domain", "local config") {
		t.Fatalf("warnings = %v", warnings)
	}
	// Agreeing, or not setting it, is silent.
	if w := mustMerge(t, cfgYAML(t, smtp("local.test")), packCfg(t, "a", smtp("local.test")), packCfg(t, "b", "protocols:\n  smtp:\n    enabled: true\n    port: 2525\n")); len(w) != 0 {
		t.Fatalf("warnings = %v, want none", w)
	}
	// The settings of a protocol taken from a pack are that pack's.
	warnings = mustMerge(t, cfgYAML(t, httpCfg("8080")), packCfg(t, "a", smtp("a.test")), packCfg(t, "b", smtp("b.test")))
	if !hasWarning(warnings, "team/b:1.0.0", "domain", "team/a:1.0.0") {
		t.Fatalf("warnings = %v", warnings)
	}
}

// TestMergeNonHTTPOverride: the id rules are the same for every protocol.
func TestMergeNonHTTPOverride(t *testing.T) {
	redis := func(mocks ...string) string {
		y := "protocols:\n  redis:\n    enabled: true\n    port: 6379\n    mocks:\n"
		for _, m := range mocks {
			id, value, _ := strings.Cut(m, "=")
			y += "      - id: " + id + "\n        command: GET\n        key: " + id + "\n        response: {type: string, value: " + value + "}\n"
		}
		return y
	}
	local := cfgYAML(t, redis("mine=local", "shared=local"))
	a := packCfg(t, "a", redis("shared=a", "dup=a", "a-only=a"))
	b := packCfg(t, "b", redis("dup=b"))
	warnings := mustMerge(t, local, a, b)

	got := map[string]string{}
	for _, m := range local.Protocols.Redis.Mocks {
		got[m.ID] = fmt.Sprint(m.Response.Value)
	}
	want := map[string]string{"mine": "local", "shared": "local", "dup": "b", "a-only": "a"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("redis mocks = %v, want %v", got, want)
	}
	if len(warnings) != 2 || !hasWarning(warnings, `redis mock "shared"`, "local config", "team/a:1.0.0") ||
		!hasWarning(warnings, `redis mock "dup"`, "team/b:1.0.0", "team/a:1.0.0") {
		t.Fatalf("warnings = %v", warnings)
	}
}

// TestMergeNameKeyedAndPlainLists covers the two kinds of list that aren't
// keyed by id: AMQP exchanges (by name, same precedence as ids) and lists
// with no key at all (appended, minus exact duplicates).
func TestMergeNameKeyedAndPlainLists(t *testing.T) {
	amqp := func(exchanges, bindings string) string {
		return "protocols:\n  amqp:\n    enabled: true\n    port: 5672\n    exchanges: [" + exchanges + "]\n    bindings: [" + bindings + "]\n"
	}
	binding := func(exchange, queue string) string { return "{exchange: " + exchange + ", queue: " + queue + "}" }

	local := cfgYAML(t, amqp("{name: orders, type: topic}", binding("orders", "q-local")))
	a := packCfg(t, "a", amqp("{name: orders, type: direct}, {name: events, type: direct}", binding("orders", "q-local")+", "+binding("events", "q-a")))
	b := packCfg(t, "b", amqp("{name: events, type: fanout}, {name: audit, type: topic}", binding("events", "q-a")+", "+binding("audit", "q-b")))
	warnings := mustMerge(t, local, a, b)

	types := map[string]string{}
	for _, e := range local.Protocols.AMQP.Exchanges {
		types[e.Name] = e.Type
	}
	if want := map[string]string{"orders": "topic", "events": "fanout", "audit": "topic"}; !reflect.DeepEqual(types, want) || len(local.Protocols.AMQP.Exchanges) != 3 {
		t.Fatalf("exchanges = %+v, want %v (local wins, later pack wins)", local.Protocols.AMQP.Exchanges, want)
	}
	if len(warnings) != 2 || !hasWarning(warnings, "amqp exchanges", `"orders"`, "local config", "team/a:1.0.0") ||
		!hasWarning(warnings, "amqp exchanges", `"events"`, "team/b:1.0.0", "team/a:1.0.0") {
		t.Fatalf("warnings = %v", warnings)
	}

	var queues []string
	for _, bd := range local.Protocols.AMQP.Bindings {
		queues = append(queues, bd.Exchange+">"+bd.Queue)
	}
	if want := []string{"orders>q-local", "events>q-a", "audit>q-b"}; !reflect.DeepEqual(queues, want) {
		t.Fatalf("bindings = %v, want %v (identical ones merged, the rest appended)", queues, want)
	}
}

// TestProtocolConfigShapeIsMergeable is the guard for the reflection the
// merge runs on. If it fails, a protocol config gained a field (or a new
// protocol was added) in a shape MergePacks has no rule for — packs would
// silently lose that content, or the merge would panic. Teach
// internal/pack/merge.go (and applyRemaps, for ports) about it, then extend
// protocolShapeError to accept it.
func TestProtocolConfigShapeIsMergeable(t *testing.T) {
	if err := pack.ProtocolShapeError(reflect.TypeOf(config.ProtocolsConfig{})); err != nil {
		t.Fatal(err)
	}
}

func TestProtocolShapeErrorCatchesUnmergeableShapes(t *testing.T) {
	type item struct{ ID string }
	type ok struct {
		Enabled bool
		Port    int
		Mode    string
		TLS     *config.TLSConfig
		Mocks   []item
	}
	if err := pack.ProtocolShapeError(reflect.TypeOf(struct {
		OK *ok `yaml:"ok,omitempty"`
	}{})); err != nil {
		t.Fatalf("a well-formed protocol was rejected: %v", err)
	}

	type noPort struct{ Enabled bool }
	type noEnabled struct{ Port int }
	type stringList struct {
		Enabled bool
		Port    int
		Topics  []string
	}
	type mapField struct {
		Enabled bool
		Port    int
		Labels  map[string]string
	}
	type secondPort struct {
		Enabled  bool
		Port     int
		DataPort int
	}
	for name, tc := range map[string]struct {
		protocols any
		want      string
	}{
		"no Port": {struct {
			P *noPort `yaml:"p"`
		}{}, "int Port"},
		"no Enabled": {struct {
			P *noEnabled `yaml:"p"`
		}{}, "bool Enabled"},
		"[]string": {struct {
			P *stringList `yaml:"p"`
		}{}, "Topics"},
		"map": {struct {
			P *mapField `yaml:"p"`
		}{}, "Labels"},
		"extra port": {struct {
			P *secondPort `yaml:"p"`
		}{}, "DataPort"},
		"not a pointer": {struct {
			P ok `yaml:"p"`
		}{}, "pointer to a struct"},
	} {
		t.Run(name, func(t *testing.T) {
			err := pack.ProtocolShapeError(reflect.TypeOf(tc.protocols))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
}
