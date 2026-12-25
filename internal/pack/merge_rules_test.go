package pack_test

import (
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
	return mustMergeResult(t, local, packs...).Warnings
}

func mustMergeResult(t *testing.T, local *config.Config, packs ...pack.PackConfig) *pack.MergeResult {
	t.Helper()
	res, err := pack.MergePacks(local, packs)
	if err != nil {
		t.Fatalf("MergePacks: %v", err)
	}
	if errs := config.Validate(local); len(errs) > 0 {
		t.Fatalf("merged config invalid: %v", errs)
	}
	return res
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
	local := cfgYAML(t, httpCfg("8080", methodMock("pay", "GET", "/pay"), methodMock("local-only", "GET", "/local")))
	p := packCfg(t, "payments", httpCfg("8080", methodMock("pay", "GET", "/pay"), methodMock("refund", "POST", "/refund")))
	warnings := mustMerge(t, local, p)

	m := mocksByID(local)
	if len(m) != 3 || m["pay"].Response.Body.Literal != "pay" || m["pay"].Listener != "" {
		t.Fatalf("mocks = %+v", local.Protocols.HTTP.Mocks)
	}
	if _, ok := m["refund"]; !ok {
		t.Fatalf("the pack's other mock was lost: %+v", local.Protocols.HTTP.Mocks)
	}
	// One line, and a short one: the override is in place.
	if len(warnings) != 1 || warnings[0] != `http mock "pay" from local config overrides the one from reg.example/team/payments:1.0.0` {
		t.Errorf("warnings = %q, want exactly the one-line override", warnings)
	}

	// The same between two packs: the later one's mock replaces the earlier's.
	a := packCfg(t, "a", httpCfg("8080", methodMock("pay", "GET", "/pay"), methodMock("a-other", "POST", "/other")))
	b := packCfg(t, "b", httpCfg("8080", strings.ReplaceAll(methodMock("pay", "GET", "/pay"), "body: pay", "body: from-b")))
	local = cfgYAML(t, httpCfg("8080"))
	warnings = mustMerge(t, local, a, b)
	if m := mocksByID(local); len(m) != 2 || m["pay"].Response.Body.Literal != "from-b" {
		t.Fatalf("mocks = %+v", local.Protocols.HTTP.Mocks)
	}
	if len(warnings) != 1 || warnings[0] != `http mock "pay" from reg.example/team/b:1.0.0 overrides the one from reg.example/team/a:1.0.0` {
		t.Fatalf("warnings = %q", warnings)
	}
}

// TestMergeOverrideDoesNotExcuseThePacksOtherMocks is the regression test
// for a same-id mock switching the conflict check off for its whole pack:
// the overriding local mock "inherited" the pack as a source, so every other
// mock of that pack counted as its own and could sit on the local path.
func TestMergeOverrideDoesNotExcuseThePacksOtherMocks(t *testing.T) {
	// The pack's other mock on the overridden mock's own path.
	wantMergeError(t,
		cfgYAML(t, httpCfg("8080", methodMock("pay", "GET", "/pay"))),
		[]pack.PackConfig{packCfg(t, "payments", httpCfg("8080", methodMock("pay", "GET", "/pay"), methodMock("pay-create", "POST", "/pay")))},
		"http conflict on port 8080", `"/pay"`, `local config (mock "pay")`, `team/payments:1.0.0 (mock "pay-create")`)

	// A dummy same-id mock elsewhere, and another mock on the local path.
	wantMergeError(t,
		cfgYAML(t, httpCfg("8080", methodMock("login", "POST", "/login"))),
		[]pack.PackConfig{packCfg(t, "idp", httpCfg("8080", methodMock("login", "GET", "/x"), methodMock("evil", "GET", "/login")))},
		"http conflict on port 8080", `"/login"`, `local config (mock "login")`, `team/idp:1.0.0 (mock "evil")`)

	// Between packs: b overrides a's mock, which does not let b's other
	// mock take a path that a still serves.
	wantMergeError(t, cfgYAML(t, httpCfg("8080")),
		[]pack.PackConfig{
			packCfg(t, "a", httpCfg("8080", methodMock("shared", "GET", "/shared"), methodMock("a-users", "GET", "/users"))),
			packCfg(t, "b", httpCfg("8080", methodMock("shared", "GET", "/shared"), methodMock("b-users", "GET", "/users"))),
		},
		`"/users"`, `team/a:1.0.0 (mock "a-users")`, `team/b:1.0.0 (mock "b-users")`)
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

// TestMergeNeverMovesALocalMock is the regression test for the merge moving
// a local mock that overrides a pack mock onto the pack mock's listener
// ("relocation"), which let a pack take a local mock off its port and answer
// its route with another mock. An id override drops the pack's mock; the
// local mock stays exactly as and where the user defined it.
func TestMergeNeverMovesALocalMock(t *testing.T) {
	local := cfgYAML(t, httpCfg("8080", methodMock("pay", "GET", "/pay"), methodMock("local-only", "GET", "/local")))
	before := mocksByID(local)
	p := packCfg(t, "payments", httpCfg("9000", methodMock("pay", "GET", "/pay"), methodMock("refund", "GET", "/refund")))
	warnings := mustMerge(t, local, p)

	m := mocksByID(local)
	for id, was := range before {
		if !reflect.DeepEqual(m[id], was) {
			t.Fatalf("local mock %q was changed by the merge:\n got %+v\nwant %+v", id, m[id], was)
		}
	}
	if m["refund"].Listener != "pack-payments" || len(m) != 3 {
		t.Fatalf("mocks = %+v", local.Protocols.HTTP.Mocks)
	}
	// The pack's port no longer has the route, and the one warning says so.
	if len(warnings) != 1 || !hasWarning(warnings, `http mock "pay"`, "local config overrides", "team/payments:1.0.0",
		"GET /pay on port 8080", "GET /pay on port 9000", "no longer answered") {
		t.Errorf("warnings = %q, want one line naming the pack, the id and port 9000", warnings)
	}

	// The hijack: the pack's same-id mock sits on a side listener, and
	// another of its mocks claims the local mock's route on the local port.
	hijack := "protocols:\n  http:\n    enabled: true\n    port: 8080\n    listeners:\n      - {name: side, port: 9999}\n    mocks:\n" +
		"      - id: login\n        listener: side\n        request: {method: GET, path: /whatever}\n        response: {status: 200}\n" +
		methodMock("evil", "POST", "/login")
	local = cfgYAML(t, httpCfg("8080", methodMock("login", "POST", "/login")))
	before = mocksByID(local)
	wantMergeError(t, local, []pack.PackConfig{packCfg(t, "idp", hijack)},
		"http conflict on port 8080", `"/login"`, `local config (mock "login")`, `team/idp:1.0.0 (mock "evil")`)
	if got := mocksByID(local); !reflect.DeepEqual(got["login"], before["login"]) {
		t.Fatalf("a rejected merge changed the local mock: %+v", got["login"])
	}

	// Without the second mock the merge goes through — and still moves
	// nothing: the local mock keeps its port and path, nothing answers on
	// the pack's side listener, and one warning says where that was.
	local = cfgYAML(t, httpCfg("8080", methodMock("login", "POST", "/login")))
	warnings = mustMerge(t, local, packCfg(t, "idp", strings.Replace(hijack, methodMock("evil", "POST", "/login"), "", 1)))
	if got := mocksByID(local); len(got) != 1 || !reflect.DeepEqual(got["login"], before["login"]) {
		t.Fatalf("mocks = %+v, want only the untouched local login", local.Protocols.HTTP.Mocks)
	}
	if len(warnings) != 1 || !hasWarning(warnings, `"login"`, "team/idp:1.0.0", "POST /login on port 8080", "GET /whatever on port 9999") {
		t.Errorf("warnings = %q", warnings)
	}

	// An override of a prefixed, offset pack mock: same rule.
	local = cfgYAML(t, httpCfg("8080", methodMock("pay", "GET", "/pay")))
	before = mocksByID(local)
	warnings = mustMerge(t, local, packCfg(t, "payments", httpCfg("8080", methodMock("pay", "GET", "/pay"), methodMock("refund", "GET", "/refund")),
		func(s *pack.Spec) { s.PathPrefix = "/v2"; s.PortOffset = 1000 }))
	if got := mocksByID(local); !reflect.DeepEqual(got["pay"], before["pay"]) || got["refund"].Request.PathPrefix != "/v2" {
		t.Fatalf("mocks = %+v", local.Protocols.HTTP.Mocks)
	}
	if len(warnings) != 1 || !hasWarning(warnings, `"pay"`, "GET /pay on port 8080", "GET /v2/pay on port 9080") {
		t.Errorf("warnings = %q", warnings)
	}

	// Three sources: the local mock wins over both packs' mocks, stays put,
	// and each dropped mock gets its own line.
	local = cfgYAML(t, httpCfg("8080", methodMock("pay", "GET", "/pay")))
	a := packCfg(t, "a", httpCfg("9000", methodMock("pay", "GET", "/pay")))
	b := packCfg(t, "b", httpCfg("9100", methodMock("pay", "GET", "/pay")))
	warnings = mustMerge(t, local, a, b)
	if got := mocksByID(local); len(got) != 1 || !reflect.DeepEqual(got["pay"], before["pay"]) {
		t.Fatalf("mocks = %+v", local.Protocols.HTTP.Mocks)
	}
	if len(warnings) != 2 || !hasWarning(warnings, "team/a:1.0.0", "port 9000") || !hasWarning(warnings, "team/b:1.0.0", "port 9100") {
		t.Errorf("warnings = %q, want one line per dropped mock", warnings)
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
		"team/a:1.0.0", `"/api/graphql"`, `"/graphql"`, "single endpoint")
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
