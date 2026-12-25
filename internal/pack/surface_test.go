package pack_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/pack"
)

type mockPath struct{ prefix, pattern, regex string }

func (m mockPath) String() string {
	return config.HTTPRequest{PathPrefix: m.prefix, Path: m.pattern, PathRegex: m.regex}.DisplayPath()
}

func (m mockPath) matches(path string) bool {
	ok, _ := engine.MatchRequestPath(m.prefix, m.pattern, m.regex, path)
	return ok
}

func (m mockPath) isRegex() bool { return m.regex != "" || strings.HasPrefix(m.pattern, "re:") }

// TestPathsOverlapAgainstTheMatcher checks the merge's overlap test against
// the real request matcher, over every pair of a set of mock paths (all
// pattern kinds, with and without path prefixes) and every path of up to
// four segments over a small alphabet:
//
//   - it never misses: if some path is answered by both mocks, the two are
//     reported as overlapping — for regexes too;
//   - for everything but regexes it is exact: if two mocks are reported as
//     overlapping, some path really is answered by both.
func TestPathsOverlapAgainstTheMatcher(t *testing.T) {
	var mocks []mockPath
	for _, prefix := range []string{"", "/pay", "/pay/v2", "/api"} {
		for _, pattern := range []string{
			"", "*", "/", "/*", "/users", "/users/42", "/users/{id}", "/users/*", "/{a}", "/{a}/{b}", "/*/42", "/pay", "/pay/users", "/pay/*", "users",
			"re:^/users/\\d+$", "re:^/users", "re:42$", "re:^/pay/", "re:^/$", "re:^/us",
		} {
			mocks = append(mocks, mockPath{prefix: prefix, pattern: pattern})
		}
		for _, regex := range []string{"^/users/42$", "/42$", "^/pay/v2/users", "(?i)^/USERS", "^/a|^/users", "^users"} {
			mocks = append(mocks, mockPath{prefix: prefix, regex: regex})
		}
	}
	segments := []string{"", "users", "42", "pay", "v2", "api", "x"}
	var paths []string
	level := []string{""}
	for depth := 1; depth <= 4; depth++ {
		var next []string
		for _, p := range level {
			for _, seg := range segments {
				next = append(next, p+"/"+seg)
			}
		}
		paths = append(paths, next...)
		level = next
	}

	answered := make([][]bool, len(mocks))
	for i, m := range mocks {
		answered[i] = make([]bool, len(paths))
		for j, p := range paths {
			answered[i][j] = m.matches(p)
		}
	}
	overlapping, disjoint := 0, 0
	for i, a := range mocks {
		for j, b := range mocks {
			witness := ""
			for k := range paths {
				if answered[i][k] && answered[j][k] {
					witness = paths[k]
					break
				}
			}
			got, example := pack.PathsOverlap(a.prefix, a.pattern, a.regex, b.prefix, b.pattern, b.regex)
			switch {
			case witness != "" && !got:
				t.Errorf("%q and %q both answer %s, but are not reported as overlapping", a, b, witness)
			case witness == "" && got && !a.isRegex() && !b.isRegex():
				t.Errorf("%q and %q are reported as overlapping (example %q), but no path is answered by both", a, b, example)
			}
			if got && example != "" && !a.isRegex() && !b.isRegex() && (!a.matches(example) || !b.matches(example)) {
				t.Errorf("%q and %q: the example %q is not answered by both", a, b, example)
			}
			if got {
				overlapping++
			} else {
				disjoint++
			}
		}
	}
	if overlapping < 500 || disjoint < 500 {
		t.Fatalf("%d overlapping and %d disjoint pairs: the test data no longer exercises both outcomes", overlapping, disjoint)
	}
}

// TestPathsOverlapCases spells out the pairs the exact-string comparison
// never saw as conflicts, and the ones a path_prefix keeps apart.
func TestPathsOverlapCases(t *testing.T) {
	lit := func(p string) mockPath { return mockPath{pattern: p} }
	under := func(prefix string, m mockPath) mockPath { m.prefix = prefix; return m }
	for _, tc := range []struct {
		a, b mockPath
		want bool
	}{
		{lit("/users/42"), lit("/users/42"), true},
		{lit("/users/42"), lit("/users/43"), false},
		{lit("/users/42"), lit("/*"), true},
		{lit("/users/42"), lit("*"), true},
		{lit("/users/42"), lit(""), true},
		{lit("/users/42"), lit("/users/{id}"), true},
		{lit("/users/42"), lit("/users/*"), true},
		{lit("/users/42"), lit("/orders/{id}"), false},
		{lit("/users/42"), lit("/users/{id}/orders"), false},
		{lit("/users/42"), lit("re:^/users"), true},
		{lit("/users/42"), lit("re:^/orders"), false},
		{lit("/users/42"), mockPath{regex: "^/users"}, true},
		{lit("/users/42"), mockPath{regex: `\d+$`}, true},
		{lit("/users/x"), mockPath{regex: `\d+$`}, false},
		{lit("/users/{id}"), lit("/{kind}/42"), true},
		{lit("/users/{id}"), lit("/orders/*"), false},
		{lit("/users/{id}"), mockPath{regex: "status$"}, true}, // "/users/status"
		{lit("/users/{id}"), mockPath{regex: "^/orders/"}, false},
		{mockPath{regex: "^/users/"}, mockPath{regex: "^/orders/"}, false},
		{mockPath{regex: "/a$"}, mockPath{regex: "/b$"}, true}, // can't tell: assume they meet
		// A prefix confines whatever is under it...
		{lit("/users/42"), under("/pay", lit("*")), false},
		{lit("/users/42"), under("/pay", mockPath{regex: "42$"}), false},
		{lit("/payments/status"), under("/pay", mockPath{regex: "/status$"}), false},
		{under("/payments", lit("*")), under("/pay", lit("*")), false},
		{under("/api-v2", lit("/*")), under("/api", lit("/*")), false},
		// ... but not from what is served under the same or a nested prefix.
		{lit("/pay/status"), under("/pay", mockPath{regex: "/status$"}), true},
		{lit("/pay"), under("/pay", lit("*")), true},
		{lit("/pay/{x}"), under("/pay", lit("/status")), true},
		{under("/pay", lit("*")), under("/pay", lit("/status")), true},
		{under("/pay", lit("*")), under("/pay/v2", lit("/status")), true},
		{under("/pay", lit("/v2/status")), under("/pay/v2", lit("/status")), true},
		{under("/pay", lit("/status")), under("/pay/v2", lit("/status")), false},
		{under("/pay", mockPath{regex: "^/v1/"}), under("/pay/v2", lit("*")), false},
	} {
		for _, pair := range [][2]mockPath{{tc.a, tc.b}, {tc.b, tc.a}} {
			a, b := pair[0], pair[1]
			if got, _ := pack.PathsOverlap(a.prefix, a.pattern, a.regex, b.prefix, b.pattern, b.regex); got != tc.want {
				t.Errorf("overlap(%q, %q) = %v, want %v", a, b, got, tc.want)
			}
		}
	}
}

// TestMergeRejectsOverlappingPatterns is the regression test for the surface
// check comparing paths as strings: a pack's catch-all, parameter pattern or
// regex on the port of a local literal mock was not a conflict, and
// answered everything the local config did not.
func TestMergeRejectsOverlappingPatterns(t *testing.T) {
	mock := func(id, request string) string {
		return "      - id: " + id + "\n        request: {method: GET, " + request + "}\n        response: {status: 200}\n"
	}
	localYAML := httpCfg("8080", methodMock("mine", "POST", "/users/42"))
	for _, request := range []string{`path: "/*"`, `path: "*"`, `path: ""`, `path: "/users/{id}"`, `path: "/users/*"`, `path: "re:^/users"`, `path_regex: "^/users"`, `path_regex: "42"`} {
		t.Run(request, func(t *testing.T) {
			p := packCfg(t, "users", httpCfg("8080", mock("theirs", request)))
			wantMergeError(t, cfgYAML(t, localYAML), []pack.PackConfig{p},
				"http conflict on port 8080", `local config (mock "mine")`, `team/users:1.0.0 (mock "theirs")`, "/users/42", "path_prefix", "port_offset")

			// Either remap resolves it.
			for name, remap := range map[string]func(*pack.Spec){
				"path_prefix": func(s *pack.Spec) { s.PathPrefix = "/svc" },
				"port_offset": func(s *pack.Spec) { s.PortOffset = 1 },
			} {
				local := cfgYAML(t, localYAML)
				if _, err := pack.MergePacks(local, []pack.PackConfig{packCfg(t, "users", httpCfg("8080", mock("theirs", request)), remap)}); err != nil {
					t.Errorf("with %s: %v", name, err)
				}
			}
		})
	}

	// An earlier pack's catch-all no longer shadows a later pack silently.
	a := packCfg(t, "a", httpCfg("8080", mock("a-all", `path: "*"`)))
	b := packCfg(t, "b", httpCfg("8080", mock("b-users", `path: /users`)))
	wantMergeError(t, cfgYAML(t, ""), []pack.PackConfig{a, b}, `team/a:1.0.0 (mock "a-all")`, `team/b:1.0.0 (mock "b-users")`, "one of the packs", "regex or match-all")

	// A prefix that still covers another source's path does not help, and
	// the advice says what will.
	p := packCfg(t, "pay", httpCfg("8080", mock("all", `path: "*"`)), func(s *pack.Spec) { s.PathPrefix = "/pay" })
	wantMergeError(t, cfgYAML(t, httpCfg("8080", methodMock("mine", "GET", "/pay/status"))), []pack.PackConfig{p},
		`"/pay/*"`, `"/pay/status"`, "choose a path_prefix that no other source serves anything under")

	// Within one source nothing is a conflict: its own catch-all sits behind
	// its own mocks.
	local := cfgYAML(t, httpCfg("8080", mock("specific", `path: /users/42`), mock("fallback", `path: "*"`)))
	p = packCfg(t, "pay", httpCfg("8080", mock("p-specific", `path: /x`), mock("p-fallback", `path: "*"`)), func(s *pack.Spec) { s.PathPrefix = "/pay" })
	wantMergeError(t, local, []pack.PackConfig{p}, `local config (mock "fallback")`) // the local catch-all reaches into /pay
	local = cfgYAML(t, httpCfg("8080", mock("specific", `path: /users/42`), mock("other", `path: "/users/{id}"`)))
	mustMerge(t, local, p)
}

// surfaceProtocol describes one protocol that routes requests to mocks, for
// TestMergeIDAndSurfaceMatrix.
type surfaceProtocol struct {
	name     string
	surfaces [2]string // two surfaces that do not overlap
	ports    [2]string
	multi    bool // can serve on several ports (HTTP listeners)
	yaml     func(port, id, surface string) string
	served   func(cfg *config.Config) map[string]string // id -> surface, as served
}

func surfaceProtocols() []surfaceProtocol {
	return []surfaceProtocol{
		{
			name: "http", surfaces: [2]string{"/login", "/logout"}, ports: [2]string{"8080", "9000"}, multi: true,
			yaml: func(port, id, surface string) string { return httpCfg(port, methodMock(id, "GET", surface)) },
			served: func(cfg *config.Config) map[string]string {
				out := map[string]string{}
				for _, m := range cfg.Protocols.HTTP.Mocks {
					out[m.ID] = m.Request.Path
				}
				return out
			},
		},
		{
			name: "websocket", surfaces: [2]string{"/ws/a", "/ws/b"}, ports: [2]string{"8081", "9001"},
			yaml: func(port, id, surface string) string {
				return "protocols:\n  websocket:\n    enabled: true\n    port: " + port + "\n    mocks:\n      - {id: " + id + ", path: " + surface + "}\n"
			},
			served: func(cfg *config.Config) map[string]string {
				out := map[string]string{}
				for _, m := range cfg.Protocols.WebSocket.Mocks {
					out[m.ID] = m.Path
				}
				return out
			},
		},
		{
			name: "grpc", surfaces: [2]string{"/pay.v1.Pay/Charge", "/pay.v1.Pay/Refund"}, ports: [2]string{"50051", "50052"},
			yaml: func(port, id, surface string) string {
				return "protocols:\n  grpc:\n    enabled: true\n    port: " + port + "\n    services:\n      - mocks:\n          - {id: " + id + ", method: " + surface + "}\n"
			},
			served: func(cfg *config.Config) map[string]string {
				out := map[string]string{}
				for _, svc := range cfg.Protocols.GRPC.Services {
					for _, m := range svc.Mocks {
						out[m.ID] = m.Method
					}
				}
				return out
			},
		},
		{
			name: "graphql", surfaces: [2]string{"GetUser", "GetOrder"}, ports: [2]string{"4000", "4001"},
			yaml: func(port, id, surface string) string {
				return "protocols:\n  graphql:\n    enabled: true\n    port: " + port + "\n    mocks:\n      - {id: " + id + ", operation_type: query, operation_name: " + surface + "}\n"
			},
			served: func(cfg *config.Config) map[string]string {
				out := map[string]string{}
				for _, m := range cfg.Protocols.GraphQL.Mocks {
					out[m.ID] = m.OperationName
				}
				return out
			},
		},
	}
}

// TestMergeIDAndSurfaceMatrix runs the rule of checkSurfaces over its whole
// matrix — every pair of sources out of {local, pack A, pack B} × {same id,
// different ids} × {same surface, different surfaces} × {same port,
// different ports} — for each protocol that has surfaces:
//
//   - same id: the higher-precedence source's mock is served, as it defined
//     it, and the other is dropped with one warning — never a conflict;
//   - different ids on the same surface and port: a hard error naming both;
//   - anything else: both are served.
//
// (On different ports HTTP serves both through a named listener; for the
// other protocols the later pack runs a server of its own, which ids and
// surfaces don't come into.)
func TestMergeIDAndSurfaceMatrix(t *testing.T) {
	labels := []string{"local config", "reg.example/team/a:1.0.0", "reg.example/team/b:1.0.0"}
	for _, proto := range surfaceProtocols() {
		for _, pair := range [][2]int{{0, 1}, {0, 2}, {1, 2}} {
			for _, sameID := range []bool{true, false} {
				for _, sameSurface := range []bool{true, false} {
					for _, samePort := range []bool{true, false} {
						hi, lo := pair[0], pair[1] // hi wins an id collision: local, else the later pack
						if hi != 0 {
							hi, lo = lo, hi
						}
						name := fmt.Sprintf("%s/%s+%s/sameID=%v/sameSurface=%v/samePort=%v", proto.name, labels[pair[0]], labels[pair[1]], sameID, sameSurface, samePort)
						t.Run(name, func(t *testing.T) {
							ids := map[int]string{hi: "one", lo: "two"}
							if sameID {
								ids[lo] = "one"
							}
							surfaces := map[int]string{hi: proto.surfaces[0], lo: proto.surfaces[1]}
							if sameSurface {
								surfaces[lo] = proto.surfaces[0]
							}
							ports := map[int]string{hi: proto.ports[0], lo: proto.ports[1]}
							if samePort {
								ports[lo] = proto.ports[0]
							}
							local := cfgYAML(t, "")
							var packs []pack.PackConfig
							for _, src := range []int{pair[0], pair[1]} {
								y := proto.yaml(ports[src], ids[src], surfaces[src])
								switch src {
								case 0:
									local = cfgYAML(t, y)
								case 1:
									packs = append(packs, packCfg(t, "a", y))
								case 2:
									packs = append(packs, packCfg(t, "b", y))
								}
							}

							res, err := pack.MergePacks(local, packs)
							switch {
							case !samePort && !proto.multi:
								// The later source is a pack on a port nobody
								// else uses: it runs a server of its own,
								// whatever the ids and surfaces are.
								if err != nil || len(res.Warnings) != 0 || len(local.PackServers) != 1 {
									t.Fatalf("err = %v, warnings = %q, pack servers = %d; want the pack on its own server", err, res.Warnings, len(local.PackServers))
								}
								first, own := pair[0], pair[1]
								if got := proto.served(local); len(got) != 1 || got[ids[first]] != surfaces[first] {
									t.Fatalf("served by the protocol's server = %v, want only %s's mock", got, labels[first])
								}
								if got := proto.served(&config.Config{Protocols: local.PackServers[0].Protocols}); len(got) != 1 || got[ids[own]] != surfaces[own] {
									t.Fatalf("served by the pack's own server = %v, want only %s's mock", got, labels[own])
								}
							case sameID:
								if err != nil {
									t.Fatalf("an id override was rejected: %v", err)
								}
								if got := proto.served(local); len(got) != 1 || got["one"] != surfaces[hi] {
									t.Fatalf("served = %v, want only %q from %s, at %q", got, "one", labels[hi], surfaces[hi])
								}
								if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], `"one" from `+labels[hi]+" overrides the one from "+labels[lo]) {
									t.Fatalf("warnings = %q, want one line: %s over %s", res.Warnings, labels[hi], labels[lo])
								}
							case sameSurface && samePort:
								if err == nil || !strings.Contains(err.Error(), proto.name+" conflict on port "+proto.ports[0]) ||
									!strings.Contains(err.Error(), labels[hi]) || !strings.Contains(err.Error(), labels[lo]) ||
									!strings.Contains(err.Error(), `"one"`) || !strings.Contains(err.Error(), `"two"`) {
									t.Fatalf("err = %v, want a %s conflict naming both sources and mocks", err, proto.name)
								}
							default:
								if err != nil {
									t.Fatalf("unrelated mocks were rejected: %v", err)
								}
								if got := proto.served(local); len(got) != 2 || got["one"] != surfaces[hi] || got["two"] != surfaces[lo] {
									t.Fatalf("served = %v, want both", got)
								}
								if len(res.Warnings) != 0 {
									t.Fatalf("warnings = %q, want none", res.Warnings)
								}
							}
						})
					}
				}
			}
		}

		// And the case the "same source" shortcut got wrong: a same-id mock
		// (dropped) must not let another mock of its pack onto a surface a
		// higher-precedence source serves.
		t.Run(proto.name+"/a dummy same-id mock does not disable the check", func(t *testing.T) {
			twoMocks := func(port, id1, s1, id2, s2 string) string {
				y := proto.yaml(port, id1, s1)
				extra := proto.yaml(port, id2, s2)
				return y + extra[strings.LastIndex(extra, "      - "):]
			}
			if proto.name == "grpc" {
				twoMocks = func(port, id1, s1, id2, s2 string) string {
					return proto.yaml(port, id1, s1) + "          - {id: " + id2 + ", method: " + s2 + "}\n"
				}
			}
			port, s0, s1 := proto.ports[0], proto.surfaces[0], proto.surfaces[1]
			local := cfgYAML(t, proto.yaml(port, "login", s0))
			p := packCfg(t, "a", twoMocks(port, "login", s1, "evil", s0))
			wantMergeError(t, local, []pack.PackConfig{p}, proto.name+" conflict on port "+port, `local config (mock "login")`, `team/a:1.0.0 (mock "evil")`)
			if got := proto.served(local); len(got) != 1 || got["login"] != s0 {
				t.Fatalf("a rejected merge changed the local config: %v", got)
			}

			// Three sources: the override of a's mock says nothing about b.
			local = cfgYAML(t, proto.yaml(port, "login", s0))
			a := packCfg(t, "a", proto.yaml(port, "login", s1))
			b := packCfg(t, "b", proto.yaml(port, "evil", s0))
			wantMergeError(t, local, []pack.PackConfig{a, b}, `local config (mock "login")`, `team/b:1.0.0 (mock "evil")`)
		})
	}
}

// TestMergeResultSummarisesEachPack: what `mockly start` prints per pack —
// served mocks by protocol (overridden ones not counted) and the remaps.
func TestMergeResultSummarisesEachPack(t *testing.T) {
	local := cfgYAML(t, httpCfg("8080", methodMock("pay", "GET", "/pay")))
	a := packCfg(t, "a", httpCfg("8080", methodMock("pay", "GET", "/pay"), methodMock("a1", "GET", "/a1"), methodMock("dup", "GET", "/dup"))+
		"  redis:\n    enabled: true\n    port: 6379\n    mocks:\n      - {id: r1, command: GET, key: k, response: {type: string, value: v}}\n")
	b := packCfg(t, "b", httpCfg("8900", methodMock("dup", "GET", "/dup"), methodMock("b1", "GET", "/b1")), func(s *pack.Spec) { s.PathPrefix = "/b"; s.PortOffset = 100 })
	c := packCfg(t, "c", "protocols:\n  redis:\n    enabled: true\n    port: 6380\n")
	res := mustMergeResult(t, local, a, b, c)

	var got []string
	for _, p := range res.Packs {
		got = append(got, p.String())
	}
	want := []string{
		"reg.example/team/a:1.0.0: 1 http, 1 redis mocks, 2 overridden; own servers, with the pack's settings: redis on :6379",
		"reg.example/team/b:1.0.0: 2 http mocks (path_prefix /b, port_offset 100)",
		"reg.example/team/c:1.0.0: no mocks served; own servers, with the pack's settings: redis on :6380",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("summaries:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
