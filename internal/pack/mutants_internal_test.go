package pack

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// These tests pin single branches of the surface model and of the pack rules
// — each one exists because a one-line mutation of the code it names used to
// pass the suite.

func shapeString(shapes []pathShape) string {
	if shapes == nil {
		return "none"
	}
	var out []string
	for _, s := range shapes {
		parts := make([]string, len(s.segs))
		for i := range s.segs {
			parts[i] = s.segs[i]
			if s.wild[i] {
				parts[i] = "?"
			}
		}
		str := strings.Join(parts, "/")
		if s.open {
			str += "/..."
		}
		out = append(out, str)
	}
	return strings.Join(out, " | ")
}

// TestWSShapesTable covers every branch of wsShapes: a literal, a bare
// parameter, a final "/*", a segment that is not simple (which opens the
// shape at that point and ends it), and a path without a leading slash.
func TestWSShapesTable(t *testing.T) {
	for _, tc := range []struct{ pattern, want string }{
		{"/chat", "/chat"},
		{"/", "/"},
		{"/a/b/c", "/a/b/c"},
		// A bare {name} is exactly one segment, whatever it is called.
		{"/rooms/{room}", "/rooms/?"},
		{"/rooms/{room}/events", "/rooms/?/events"},
		{"/{a}/{b}", "/?/?"},
		// A final "*" matches everything after it.
		{"/feeds/*", "/feeds/..."},
		{"/*", "/..."},
		{"/rooms/{room}/*", "/rooms/?/..."},
		// Anything else can match across "/": open from there, and nothing
		// after it narrows the shape.
		{"/a/{id:[0-9]+}/b", "/a/..."},
		{"/{id:[0-9]+}", "/..."},
		{"/a*/b", "/..."},
		{"/x/v{n}/y", "/x/..."},
		{"/x/{a}{b}", "/x/..."},
		{"/x/*/y", "/x/..."},
		{"/x/{a}/*/y/{b}", "/x/?/..."},
		// Never served.
		{"chat", "none"},
		{"", "none"},
		{"*", "none"},
		{"{id}", "none"},
	} {
		if got := shapeString(wsShapes(tc.pattern)); got != tc.want {
			t.Errorf("wsShapes(%q) = %s, want %s", tc.pattern, got, tc.want)
		}
	}
}

// TestWSShapesOverlap states what the shapes are for: which WebSocket paths
// of two sources can meet.
func TestWSShapesOverlap(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"/chat", "/chat", true},
		{"/chat", "/chats", false},
		{"/chat", "/chat/x", false},
		{"/rooms/{id}", "/rooms/lobby", true},
		{"/rooms/{id}", "/rooms/lobby/x", false},
		{"/rooms/{id}", "/halls/lobby", false},
		{"/rooms/{a}", "/{b}/lobby", true},
		{"/feeds/*", "/feeds/a/b", true},
		{"/feeds/*", "/feed", false},
		{"/*", "/anything/at/all", true},
		{"/a/{id:[0-9]+}", "/a/b/c", true},  // not modelled: everything under /a
		{"/a/{id:[0-9]+}", "/b/1", false},   // … and nothing elsewhere
		{"/x*", "/y", true},                 // not modelled from the first segment
		{"/a/*/c", "/a/b", true},            // a "*" that is not last
		{"/a/{id:[0-9]+}/tail", "/a", true}, // conservative: the open shape starts at /a
	} {
		for _, pair := range [][2]string{{tc.a, tc.b}, {tc.b, tc.a}} {
			a := surfaceClaim{proto: "websocket", shapes: wsShapes(pair[0])}
			b := surfaceClaim{proto: "websocket", shapes: wsShapes(pair[1])}
			if got, _ := a.overlap(b); got != tc.want {
				t.Errorf("websocket %q vs %q: overlap = %v, want %v", pair[0], pair[1], got, tc.want)
			}
		}
	}
}

// TestRegexShapesTable covers every branch of regexShapes. A regex is
// searched for anywhere in the path, so only "^" followed by a
// case-sensitive literal narrows it.
func TestRegexShapesTable(t *testing.T) {
	const everything = "/..."
	for _, tc := range []struct{ expr, want string }{
		{`^/api/v1/users`, "/api/v1/..."},
		{`^/api/v1/users/\d+$`, "/api/v1/users/..."},
		{`^/a/b$`, "/a/..."},
		// The last literal segment may go on ("^/users" matches "/users2").
		{`^/users`, "/..."},
		{`^/users/`, "/users/..."},
		// Not anchored: matches anywhere.
		{`/api/users`, everything},
		{`/api/\d+`, everything},
		{`.*/admin/x`, everything},
		{`\d/admin/x`, everything},
		{`[a-z]+`, everything},
		{`^`, everything},
		{`^(/a|/b)`, everything},
		{`^/a|^/b`, everything},
		{`^\d+`, everything},
		// Case-insensitive literals are not literals.
		{`(?i)^/api/users`, everything},
		{`^(?i)/api/users`, everything},
		{`^/API/(?i:users)/x`, "/API/..."},
		// Anchored to something no path starts with; or not a regex at all.
		{`^api/users`, "none"},
		{`[`, "none"},
		{`(`, "none"},
	} {
		if got := shapeString(regexShapes(tc.expr)); got != tc.want {
			t.Errorf("regexShapes(%q) = %s, want %s", tc.expr, got, tc.want)
		}
	}
}

// TestRegexAgainstPatternOverlap: the shapes of a regex are what a regex is
// compared with when the other side is a pattern (a literal is tested
// against the regex itself). Each pair here has a real request both answer.
func TestRegexAgainstPatternOverlap(t *testing.T) {
	for _, tc := range []struct{ regex, pattern, both string }{
		{`.*/admin/x`, "/users/*", "/users/admin/x"}, // a literal that is not anchored
		{`\d/admin/`, "/users/*", "/users/1/admin/"},
		{`(?i)^/api/`, "/API/*", "/API/x"}, // case-insensitive
		{`^(?i)/api/`, "/Api/{id}", "/Api/7"},
		{`^/users`, "/users2/*", "/users2/x"}, // the last segment goes on
		{`^/users`, "/{any}/profile", "/users/profile"},
	} {
		a, b := pathClaim("http", 1, "a", "", "", tc.regex), pathClaim("http", 1, "b", "", tc.pattern, "")
		if !a.matches(tc.both) || !b.matches(tc.both) {
			t.Fatalf("test bug: %q is not answered by both %q and %q", tc.both, tc.regex, tc.pattern)
		}
		if hit, _ := a.overlap(b); !hit {
			t.Errorf("path_regex %q and path %q do not overlap, but both answer %s", tc.regex, tc.pattern, tc.both)
		}
		if hit, _ := b.overlap(a); !hit {
			t.Errorf("path %q and path_regex %q do not overlap, but both answer %s", tc.pattern, tc.regex, tc.both)
		}
	}
	// An invalid regex, or one anchored to a non-path, answers nothing.
	for _, never := range []string{`[`, `^api/`} {
		a, b := pathClaim("http", 1, "a", "", "", never), pathClaim("http", 1, "b", "", "/users/*", "")
		if hit, _ := a.overlap(b); hit {
			t.Errorf("path_regex %q overlaps /users/*, but it matches no path", never)
		}
	}
}

// TestPathShapeOverlapsLengths pins the three length conditions of
// pathShape.overlaps one by one.
func TestPathShapeOverlapsLengths(t *testing.T) {
	shape := func(open bool, segs ...string) pathShape {
		s := literalShape(append([]string{""}, segs...), open)
		for i, seg := range s.segs {
			s.wild[i] = seg == "?"
		}
		return s
	}
	for _, tc := range []struct {
		a, b pathShape
		want bool
	}{
		{shape(false, "a"), shape(false, "a"), true},
		{shape(false, "a"), shape(false, "a", "b"), false}, // closed/closed, lengths differ
		{shape(false, "?"), shape(false, "?", "?"), false},
		{shape(false, "a"), shape(true, "a", "b"), false}, // the closed one is shorter
		{shape(false, "a", "b"), shape(true, "a"), true},  // the open one is shorter
		{shape(true, "a"), shape(true, "a", "b"), true},
		{shape(true, "a"), shape(true, "b", "c"), false},
		{shape(false, "a", "b"), shape(true), true},
		{shape(false, "?", "b"), shape(false, "a", "?"), true},
		{shape(false, "?", "b"), shape(false, "a", "c"), false},
	} {
		if got := tc.a.overlaps(tc.b); got != tc.want {
			t.Errorf("%s overlaps %s = %v, want %v", shapeString([]pathShape{tc.a}), shapeString([]pathShape{tc.b}), got, tc.want)
		}
		if got := tc.b.overlaps(tc.a); got != tc.want {
			t.Errorf("%s overlaps %s = %v, want %v", shapeString([]pathShape{tc.b}), shapeString([]pathShape{tc.a}), got, tc.want)
		}
	}
}

// TestGRPCMethodOverlap: the same method, or "*" on either side.
func TestGRPCMethodOverlap(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"/pay.Pay/Charge", "/pay.Pay/Charge", true},
		{"/pay.Pay/Charge", "/pay.Pay/Refund", false},
		{"*", "/pay.Pay/Charge", true},
		{"/pay.Pay/Charge", "*", true},
		{"*", "*", true},
	} {
		a, b := surfaceClaim{proto: "grpc", method: tc.a}, surfaceClaim{proto: "grpc", method: tc.b}
		if got, _ := a.overlap(b); got != tc.want {
			t.Errorf("grpc %q vs %q: overlap = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// TestGraphQLOperationTypeOverlap: an operation type is compared without
// regard to case, and an empty one matches every type — on either side.
func TestGraphQLOperationTypeOverlap(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"query", "query", true},
		{"query", "Query", true},
		{"MUTATION", "mutation", true},
		{"query", "mutation", false},
		{"", "mutation", true},
		{"mutation", "", true},
		{"", "", true},
	} {
		a := surfaceClaim{proto: "graphql", opType: tc.a, opName: "Op"}
		b := surfaceClaim{proto: "graphql", opType: tc.b, opName: "Op"}
		if got, _ := a.overlap(b); got != tc.want {
			t.Errorf("graphql type %q vs %q: overlap = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
	// The type is not the whole answer: the names still have to meet.
	a := surfaceClaim{proto: "graphql", opType: "query", opName: "A"}
	b := surfaceClaim{proto: "graphql", opType: "query", opName: "B"}
	if got, _ := a.overlap(b); got {
		t.Error("query A and query B overlap")
	}
}

// TestOperationNamesOverlapTable covers every branch of
// operationNamesOverlap, in both argument orders.
func TestOperationNamesOverlapTable(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		// exact against exact
		{"GetUser", "GetUser", true},
		{"GetUser", "GetOrder", false},
		{"GetUser", "getuser", false},
		// exact against any
		{"GetUser", "", true},
		// exact against a prefix
		{"GetUser", "Get*", true},
		{"Get", "Get*", true},
		{"ListUsers", "Get*", false},
		{"Ge", "Get*", false},
		{"GetUser", "*", true},
		// exact against a regex: the regex is applied
		{"GetUser", "re:^Get", true},
		{"GetUser", "re:User$", true},
		{"GetUser", "re:^List", false},
		{"GetUser", "re:[", false}, // an invalid regex matches nothing
		// any / regex against anything that is not exact: assumed to meet
		{"", "", true},
		{"", "Get*", true},
		{"", "re:^Get", true},
		{"re:^Get", "re:^List", true},
		{"re:^List", "Get*", true},
		// two prefixes: one must be a prefix of the other
		{"Get*", "GetUser*", true},
		{"Get*", "Get*", true},
		{"*", "Get*", true},
		{"Get*", "List*", false},
		{"GetA*", "GetB*", false},
	} {
		if got := operationNamesOverlap(tc.a, tc.b); got != tc.want {
			t.Errorf("operationNamesOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := operationNamesOverlap(tc.b, tc.a); got != tc.want {
			t.Errorf("operationNamesOverlap(%q, %q) = %v, want %v", tc.b, tc.a, got, tc.want)
		}
	}
}

// --- checkPackRules ---------------------------------------------------------

// idList is a list of entries with an ID, somewhere in a protocol config.
type idList struct {
	fields []int  // the field indices from the protocol struct down to the list
	name   string // as checkPackRules names it: "protocols.grpc.services[0].mocks"
}

func idListsOf(t reflect.Type, fields []int, name string) []idList {
	var out []idList
	for j := 0; j < t.NumField(); j++ {
		f := t.Field(j)
		if f.Type.Kind() != reflect.Slice || f.Type.Elem().Kind() != reflect.Struct {
			continue
		}
		path := append(append([]int{}, fields...), j)
		list := name + "." + yamlName(f.Tag.Get("yaml"))
		if _, ok := f.Type.Elem().FieldByName("ID"); ok {
			out = append(out, idList{path, list})
		}
		out = append(out, idListsOf(f.Type.Elem(), path, list+"[0]")...)
	}
	return out
}

// fill puts a list with the given ids at the end of l's path in proto (a
// protocol config struct), with one parent entry at every level above it.
func (l idList) fill(proto reflect.Value, ids ...string) {
	cur := proto
	for depth, j := range l.fields {
		n := 1
		if depth == len(l.fields)-1 {
			n = len(ids)
		}
		list := reflect.MakeSlice(cur.Field(j).Type(), n, n)
		for k := 0; k < n; k++ {
			id := list.Index(k).FieldByName("ID")
			if !id.IsValid() {
				continue
			}
			if depth == len(l.fields)-1 {
				id.SetString(ids[k])
			} else {
				id.SetString(fmt.Sprintf("parent-%d", depth))
			}
		}
		cur.Field(j).Set(list)
		cur = cur.Field(j).Index(0)
	}
}

// TestPackRulesRequireIDsInEveryList is the id rule for packs, checked over
// every list of every protocol config by reflection — so a list added later
// is covered without anybody remembering to: each entry needs an id, unique
// within its protocol.
func TestPackRulesRequireIDsInEveryList(t *testing.T) {
	pt := reflect.TypeOf(config.ProtocolsConfig{})
	total := 0
	for i := 0; i < pt.NumField(); i++ {
		proto := yamlName(pt.Field(i).Tag.Get("yaml"))
		lists := idListsOf(pt.Field(i).Type.Elem(), nil, "protocols."+proto)
		if len(lists) == 0 {
			t.Errorf("protocols.%s has no list of entries with an ID: a pack's entries must be identifiable — give them an ID, or teach this test (and checkPackRules) the new shape", proto)
			continue
		}
		total += len(lists)
		check := func(l idList, ids ...string) error {
			cfg := &config.Config{}
			pv := reflect.ValueOf(&cfg.Protocols).Elem().Field(i)
			pv.Set(reflect.New(pv.Type().Elem()))
			l.fill(pv.Elem(), ids...)
			return checkPackRules(cfg, "team/p:1.0.0")
		}
		idProblem := func(err error) bool {
			return err != nil && (strings.Contains(err.Error(), "has no id") || strings.Contains(err.Error(), "used twice"))
		}
		for _, l := range lists {
			// No id at all, at each position.
			for _, tc := range []struct {
				ids []string
				at  int
			}{{[]string{""}, 0}, {[]string{"", "b"}, 0}, {[]string{"a", ""}, 1}, {[]string{"a", "b", ""}, 2}} {
				err := check(l, tc.ids...)
				want := fmt.Sprintf("%s[%d] has no id", l.name, tc.at)
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%s with ids %q: err = %v, want %q", l.name, tc.ids, err, want)
				} else if !strings.Contains(err.Error(), "pack team/p:1.0.0 breaks the rules for packs") {
					t.Errorf("%s: the error does not name the pack: %v", l.name, err)
				}
			}
			// Two entries without an id are two problems, not a duplicate "".
			if err := check(l, "", ""); err == nil || strings.Count(err.Error(), "has no id") != 2 || strings.Contains(err.Error(), "used twice") {
				t.Errorf("%s with two id-less entries: err = %v, want two \"has no id\" problems", l.name, err)
			}
			// The same id twice.
			err := check(l, "dup", "other", "dup")
			want := fmt.Sprintf("%s[2]: id %q is used twice in protocols.%s", l.name, "dup", proto)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s with a duplicate id: err = %v, want %q", l.name, err, want)
			}
			// Distinct ids: no id problem (other rules may still apply to
			// such a bare entry — a WebSocket path, a gRPC method).
			if err := check(l, "a", "b", "c"); idProblem(err) {
				t.Errorf("%s with distinct ids: %v", l.name, err)
			}
		}
		// Unique within the protocol, not just within the list.
		for a := 0; a < len(lists); a++ {
			for b := a + 1; b < len(lists); b++ {
				la, lb := lists[a], lists[b]
				if len(la.fields) != 1 || len(lb.fields) != 1 {
					continue
				}
				cfg := &config.Config{}
				pv := reflect.ValueOf(&cfg.Protocols).Elem().Field(i)
				pv.Set(reflect.New(pv.Type().Elem()))
				la.fill(pv.Elem(), "same")
				lb.fill(pv.Elem(), "same")
				err := checkPackRules(cfg, "p")
				want := fmt.Sprintf("%s[0]: id %q is used twice in protocols.%s", lb.name, "same", proto)
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%s and %s sharing an id: err = %v, want %q", la.name, lb.name, err, want)
				}
			}
		}
	}
	if total < pt.NumField() {
		t.Fatalf("only %d id lists found over %d protocols: the reflection walk is broken", total, pt.NumField())
	}

	// A nested list is reached: gRPC mocks live under services.
	found := false
	for _, l := range idListsOf(reflect.TypeOf(config.GRPCConfig{}), nil, "protocols.grpc") {
		found = found || l.name == "protocols.grpc.services[0].mocks"
	}
	if !found {
		t.Error("the gRPC mocks under services are not among the lists checked")
	}
}

// TestPackRulesIDsAreScopedToTheProtocol: the same id in two protocols is
// fine — ids are keyed per protocol.
func TestPackRulesIDsAreScopedToTheProtocol(t *testing.T) {
	cfg := &config.Config{}
	cfg.Protocols.HTTP = &config.HTTPConfig{Mocks: []config.HTTPMock{{ID: "x"}}}
	cfg.Protocols.WebSocket = &config.WebSocketConfig{Mocks: []config.WebSocketMock{{ID: "x", Path: "/ws"}}}
	cfg.Protocols.CoAP = &config.CoAPConfig{Mocks: []config.CoAPMock{{ID: "x"}}}
	cfg.Scenarios = []config.Scenario{{ID: "x"}}
	if err := checkPackRules(cfg, "p"); err != nil {
		t.Fatalf("the same id in different protocols (and a scenario) was refused: %v", err)
	}
	// An empty config breaks no rule.
	if err := checkPackRules(&config.Config{}, "p"); err != nil {
		t.Fatal(err)
	}
}

func TestPackRulesScenarios(t *testing.T) {
	for _, tc := range []struct {
		ids  []string
		want []string
	}{
		{[]string{"a", "b"}, nil},
		{[]string{""}, []string{"scenarios[0] has no id"}},
		{[]string{"a", ""}, []string{"scenarios[1] has no id"}},
		{[]string{"a", "b", "a"}, []string{`scenarios[2]: id "a" is used twice`}},
		{[]string{"a", "a"}, []string{`scenarios[1]: id "a" is used twice`}},
		{[]string{"", "a", "a", ""}, []string{"scenarios[0] has no id", `scenarios[2]: id "a" is used twice`, "scenarios[3] has no id"}},
	} {
		cfg := &config.Config{}
		for _, id := range tc.ids {
			cfg.Scenarios = append(cfg.Scenarios, config.Scenario{ID: id})
		}
		err := checkPackRules(cfg, "team/p:1.0.0")
		if len(tc.want) == 0 {
			if err != nil {
				t.Errorf("scenarios %q: %v", tc.ids, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("scenarios %q accepted, want %q", tc.ids, tc.want)
			continue
		}
		for _, w := range tc.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("scenarios %q: err = %v, want %q", tc.ids, err, w)
			}
		}
		if n := strings.Count(err.Error(), "\n  - "); n != len(tc.want) {
			t.Errorf("scenarios %q: %d problems reported, want %d: %v", tc.ids, n, len(tc.want), err)
		}
	}
}

func TestPackRulesGRPCMethodAndWebSocketPath(t *testing.T) {
	grpc := func(methods ...string) *config.Config {
		cfg := &config.Config{}
		svc := config.GRPCService{}
		for i, m := range methods {
			svc.Mocks = append(svc.Mocks, config.GRPCMock{ID: fmt.Sprintf("m%d", i), Method: m})
		}
		cfg.Protocols.GRPC = &config.GRPCConfig{Services: []config.GRPCService{{}, svc}}
		return cfg
	}
	if err := checkPackRules(grpc("/pay.Pay/Charge", "*"), "p"); err != nil {
		t.Errorf("gRPC mocks with methods refused: %v", err)
	}
	err := checkPackRules(grpc("/pay.Pay/Charge", ""), "p")
	if want := `protocols.grpc.services[1].mocks[1] ("m1") has no method`; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want %q", err, want)
	}

	ws := func(path string) error {
		cfg := &config.Config{}
		cfg.Protocols.WebSocket = &config.WebSocketConfig{Mocks: []config.WebSocketMock{{ID: "ok", Path: "/ok"}, {ID: "w", Path: path}}}
		return checkPackRules(cfg, "p")
	}
	for _, ok := range []string{"/chat", "/rooms/{room}/events", "/feeds/*"} {
		if err := ws(ok); err != nil {
			t.Errorf("simple WebSocket path %q refused: %v", ok, err)
		}
	}
	// Each of these is a path the router accepts, so config.Validate does
	// not refuse it: only the pack rule does.
	for _, bad := range []string{"/a/{id:[0-9]+}", "/a*", "/v{n}/x"} {
		if err := config.CheckWebSocketPath(bad); err != nil {
			t.Fatalf("test bug: %q is not registrable: %v", bad, err)
		}
		err := ws(bad)
		if want := `protocols.websocket.mocks[1] ("w"): path "` + bad + `"`; err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "not supported in a pack") {
			t.Errorf("WebSocket path %q: err = %v, want %q and the rule", bad, err, want)
		}
	}
}

// --- side-effecting config fields --------------------------------------------

// camelWords splits a Go identifier into lower-case words: "SaveTo" ->
// [save to], "ProxyURL" -> [proxy url], "PassivePortStart" -> [passive port
// start].
func camelWords(name string) []string {
	var words []string
	start := 0
	for i := 1; i <= len(name); i++ {
		boundary := i == len(name)
		if !boundary {
			prevUpper, upper := name[i-1] >= 'A' && name[i-1] <= 'Z', name[i] >= 'A' && name[i] <= 'Z'
			nextLower := i+1 < len(name) && name[i+1] >= 'a' && name[i+1] <= 'z'
			boundary = (upper && !prevUpper) || (upper && prevUpper && nextLower) || name[i] == '_'
		}
		if boundary {
			if w := strings.Trim(strings.ToLower(name[start:i]), "_"); w != "" {
				words = append(words, w)
			}
			start = i
		}
	}
	return words
}

// reachesOutside reports whether a config field's name suggests that it makes
// Mockly reach outside the mock it belongs to: call a URL, connect to or
// write to somewhere, run something.
func reachesOutside(field string) bool {
	words := camelWords(field)
	for i, w := range words {
		switch strings.TrimSuffix(w, "s") {
		case "url", "target", "upstream", "proxy", "proxie", "forward", "forwarding", "callback", "command", "script",
			"exec", "execute", "hook", "webhook":
			return true
		}
		if i+1 < len(words) && ((w == "save" && words[i+1] == "to") || (w == "store" && words[i+1] == "dir")) {
			return true
		}
	}
	return false
}

func TestReachesOutsideNames(t *testing.T) {
	for _, yes := range []string{"URL", "Target", "SaveTo", "StoreDir", "Upstream", "UpstreamURL", "ProxyTo", "Proxy", "ForwardTo", "Forward",
		"CallbackURL", "Callbacks", "Command", "Script", "ExecArgs", "Exec", "HookURL", "Hooks", "Webhooks", "Webhook", "TargetAddr", "NotifyURL"} {
		if !reachesOutside(yes) {
			t.Errorf("reachesOutside(%q) = false", yes)
		}
	}
	for _, no := range []string{"ID", "Source", "Path", "PathPrefix", "Description", "Port", "PassivePortStart", "Headers", "Body", "Record", "Listener"} {
		if reachesOutside(no) {
			t.Errorf("reachesOutside(%q) = true", no)
		}
	}
}

// TestNoUnreviewedOutboundConfigFields is the tripwire for guarantee G4 of
// MergePacks ("at request time a pack's mock only produces its own
// response"). A pack is third-party content, and everything in a config that
// makes Mockly call out, write to disk or run something has to be switched
// off for packs or put behind a capability. That only holds for the fields
// that existed when the pack code was written — so this test walks every
// struct reachable from a protocol config or a scenario and fails on any
// field whose name looks like one of those and is not listed here.
func TestNoUnreviewedOutboundConfigFields(t *testing.T) {
	// field -> how packs are kept from (ab)using it.
	reviewed := map[string]string{
		"HTTPMock.Webhooks":            "capability webhooks: removed by the merge (restrict) unless the packs: entry allows it",
		"Webhook.URL":                  "capability webhooks; public addresses only without local-network (Webhook.PublicOnly)",
		"HTTPRecordConfig.Target":      "never for a pack: LoadPackConfig drops http.record",
		"HTTPRecordConfig.SaveTo":      "never for a pack: LoadPackConfig drops http.record",
		"SNMPTrap.Target":              "capability snmp-traps: traps removed by the merge (restrict) unless allowed",
		"NATSJetStreamConfig.StoreDir": "never for a pack: LoadPackConfig clears it",
		// Not outbound at all: the client command a mock matches.
		"RedisMock.Command":     "a matcher: the Redis command the mock answers",
		"MemcachedMock.Command": "a matcher: the Memcached command the mock answers",
	}

	found := map[string]bool{}
	seen := map[reflect.Type]bool{}
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walk(t.Elem())
		case reflect.Map:
			walk(t.Key())
			walk(t.Elem())
		case reflect.Struct:
			if seen[t] {
				return
			}
			seen[t] = true
			for i := 0; i < t.NumField(); i++ {
				f := t.Field(i)
				if f.IsExported() && reachesOutside(f.Name) {
					found[t.Name()+"."+f.Name] = true
				}
				walk(f.Type)
			}
		}
	}
	walk(reflect.TypeOf(config.ProtocolsConfig{}))
	walk(reflect.TypeOf(config.Scenario{}))

	if len(seen) < 40 {
		t.Fatalf("only %d config structs walked: the walk is broken", len(seen))
	}
	for field := range found {
		if _, ok := reviewed[field]; !ok {
			t.Errorf("config field %s looks like it makes Mockly reach outside a mock (an address it calls, a place it writes to, something it runs), "+
				"and nobody has decided what a pack may do with it. A pack is untrusted third-party content: decide how packs are restricted from this field — "+
				"drop it in LoadPackConfig (internal/pack/load.go), or put it behind a Capability that merger.restrict (internal/pack/merge.go) enforces, "+
				"with tests — and then add it to the reviewed list in this test, saying which", field)
		}
	}
	for field, how := range reviewed {
		if !found[field] {
			t.Errorf("reviewed field %s (%s) no longer exists under that name: if it was renamed, make sure packs are still restricted from it, and update this list", field, how)
		}
	}

	// The fields above are reached through these, which the pack code names.
	for _, tc := range []struct {
		in    any
		field string
		want  reflect.Type
	}{
		{config.HTTPConfig{}, "Record", reflect.TypeOf(&config.HTTPRecordConfig{})},
		{config.HTTPMock{}, "Webhooks", reflect.TypeOf([]config.Webhook{})},
		{config.SNMPConfig{}, "Traps", reflect.TypeOf([]config.SNMPTrap{})},
		{config.NATSConfig{}, "JetStream", reflect.TypeOf(&config.NATSJetStreamConfig{})},
		{config.Scenario{}, "Faults", reflect.TypeOf(&config.ProtocolFaults{})},
	} {
		f, ok := reflect.TypeOf(tc.in).FieldByName(tc.field)
		if !ok || f.Type != tc.want {
			t.Errorf("%T.%s is no longer a %s: check that packs are still restricted from it", tc.in, tc.field, tc.want)
		}
	}

	// Webhooks are removed wherever they are: restrict finds them by type,
	// so every []Webhook in a protocol config is covered — but only there.
	hookType := reflect.TypeOf([]config.Webhook{})
	inScenario := false
	seen = map[reflect.Type]bool{}
	var has func(t reflect.Type) bool
	has = func(t reflect.Type) bool {
		if t == hookType {
			return true
		}
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			return has(t.Elem())
		case reflect.Struct:
			if seen[t] {
				return false
			}
			seen[t] = true
			for i := 0; i < t.NumField(); i++ {
				if has(t.Field(i).Type) {
					return true
				}
			}
		}
		return false
	}
	inScenario = has(reflect.TypeOf(config.Scenario{}))
	if inScenario {
		t.Error("a scenario can now carry webhooks, which merger.restrict does not remove (it only walks the protocols): extend it, with a test")
	}
}

// TestCheckLockedHostOnlyForAnUnlockedRefOfTheSameRepository pins the two
// conditions under which a lock entry is NOT taken for a stale pin of a
// host-less ref: the ref is locked under the current default host already,
// or the entry is another repository that merely ends in the same
// namespace/name.
func TestCheckLockedHostOnlyForAnUnlockedRefOfTheSameRepository(t *testing.T) {
	t.Setenv(defaultHostEnv, "default.example")
	specs, err := ParseSpecs([]config.PackSpec{{Ref: "acme/p:1.0.0"}})
	if err != nil {
		t.Fatal(err)
	}
	entry := func(ref string) LockEntry { return LockEntry{Ref: ref, Tag: "1.0.0", ResolvedTag: "1.0.0"} }

	// Locked under the current default: an entry from another host is some
	// other install's business, not a reason to refuse.
	lock := &LockFile{Version: LockVersion, Packs: []LockEntry{entry("old.example/acme/p"), entry("default.example/acme/p")}}
	if err := checkLockedHost(lock, specs[0], specs); err != nil {
		t.Errorf("the ref is locked from the current default host, and was refused: %v", err)
	}
	// Not locked: the other host's entry is the stale pin.
	lock = &LockFile{Version: LockVersion, Packs: []LockEntry{entry("old.example/acme/p")}}
	if err := checkLockedHost(lock, specs[0], specs); err == nil || !strings.Contains(err.Error(), "pins it from old.example") {
		t.Errorf("err = %v, want the changed default refused", err)
	}
	// "reg.example/team/acme/p" is the pack team/acme/p, not acme/p from the
	// host "reg.example/team".
	lock = &LockFile{Version: LockVersion, Packs: []LockEntry{entry("reg.example/team/acme/p"), entry("reg.example/xacme/p")}}
	if err := checkLockedHost(lock, specs[0], specs); err != nil {
		t.Errorf("another repository's lock entry was taken for a pin of acme/p: %v", err)
	}
	// A ref written with its host never depends on the default.
	explicit, err := ParseSpecs([]config.PackSpec{{Ref: "default.example/acme/p:1.0.0"}})
	if err != nil {
		t.Fatal(err)
	}
	lock = &LockFile{Version: LockVersion, Packs: []LockEntry{entry("old.example/acme/p")}}
	if err := checkLockedHost(lock, explicit[0], explicit); err != nil {
		t.Errorf("a ref with an explicit host was refused: %v", err)
	}
}
