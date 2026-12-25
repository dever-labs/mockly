package config

import (
	"strings"
	"testing"
)

// TestSplitWebSocketPathTable pins the classification of every kind of
// segment: the pack overlap check (pack.wsShapes) and the pack rule
// (SimpleWebSocketPath) are both built on it.
func TestSplitWebSocketPathTable(t *testing.T) {
	lit := func(s string) WebSocketPathSegment { return WebSocketPathSegment{Text: s, Simple: true} }
	param := func(s string) WebSocketPathSegment { return WebSocketPathSegment{Text: s, Param: true, Simple: true} }
	other := func(s string) WebSocketPathSegment { return WebSocketPathSegment{Text: s} }
	rest := WebSocketPathSegment{Text: "*", Rest: true, Simple: true}
	strayRest := WebSocketPathSegment{Text: "*", Rest: true}

	for _, tc := range []struct {
		path string
		want []WebSocketPathSegment
	}{
		{"/chat", []WebSocketPathSegment{lit("chat")}},
		{"/", []WebSocketPathSegment{lit("")}},
		{"/a/b", []WebSocketPathSegment{lit("a"), lit("b")}},
		{"/a/", []WebSocketPathSegment{lit("a"), lit("")}},
		{"/a.b-c_d~e/x:y", []WebSocketPathSegment{lit("a.b-c_d~e"), lit("x:y")}},
		// A bare {name}: letters, digits, "_" and "-".
		{"/rooms/{room}/events", []WebSocketPathSegment{lit("rooms"), param("{room}"), lit("events")}},
		{"/{a}", []WebSocketPathSegment{param("{a}")}},
		{"/{Room_Id-2}", []WebSocketPathSegment{param("{Room_Id-2}")}},
		{"/{ABC}/{xyz}/{019}", []WebSocketPathSegment{param("{ABC}"), param("{xyz}"), param("{019}")}},
		// A final "*" is the rest; a "*" elsewhere is not modelled.
		{"/feeds/*", []WebSocketPathSegment{lit("feeds"), rest}},
		{"/*", []WebSocketPathSegment{rest}},
		{"/*/a", []WebSocketPathSegment{strayRest, lit("a")}},
		{"/a/*/*", []WebSocketPathSegment{lit("a"), strayRest, rest}},
		// Everything else with braces or "*" is not simple — and not a param.
		{"/{id:[0-9]+}", []WebSocketPathSegment{other("{id:[0-9]+}")}},
		{"/{id:}", []WebSocketPathSegment{other("{id:}")}},
		{"/{a.b}", []WebSocketPathSegment{other("{a.b}")}},
		{"/{a b}", []WebSocketPathSegment{other("{a b}")}},
		{"/{}", []WebSocketPathSegment{other("{}")}},
		{"/a*", []WebSocketPathSegment{other("a*")}},
		{"/*a", []WebSocketPathSegment{other("*a")}},
		{"/{x}*", []WebSocketPathSegment{other("{x}*")}},
		{"/v{n}", []WebSocketPathSegment{other("v{n}")}},
		{"/{n}v", []WebSocketPathSegment{other("{n}v")}},
		{"/{a}{b}", []WebSocketPathSegment{other("{a}{b}")}},
		{"/{a", []WebSocketPathSegment{other("{a")}},
		{"/a}", []WebSocketPathSegment{other("a}")}},
		{"/{", []WebSocketPathSegment{other("{")}},
		{"/}", []WebSocketPathSegment{other("}")}},
		{"/**", []WebSocketPathSegment{other("**")}},
	} {
		got := SplitWebSocketPath(tc.path)
		if len(got) != len(tc.want) {
			t.Errorf("SplitWebSocketPath(%q) = %+v, want %+v", tc.path, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("SplitWebSocketPath(%q)[%d] = %+v, want %+v", tc.path, i, got[i], tc.want[i])
			}
		}
	}
}

// TestSimpleWebSocketPathTable: what a pack may use, and why not.
func TestSimpleWebSocketPathTable(t *testing.T) {
	for _, ok := range []string{"/", "/chat", "/a/b/c", "/rooms/{room}", "/rooms/{room}/events", "/{a}/{b}", "/feeds/*", "/*", "/rooms/{room}/*", "/{Room_Id-2}"} {
		if err := SimpleWebSocketPath(ok); err != nil {
			t.Errorf("SimpleWebSocketPath(%q) = %v, want it accepted", ok, err)
		}
	}
	const notSupported = "is not supported in a pack"
	for _, tc := range []struct{ path, want string }{
		{"", `must start with "/"`},
		{"chat", `must start with "/"`},
		{"{id}", `must start with "/"`},
		{"*", `must start with "/"`},
		{"/a/{id:[0-9]+}", `segment "{id:[0-9]+}" ` + notSupported},
		{"/a*", `segment "a*" ` + notSupported},
		{"/{x}*", `segment "{x}*" ` + notSupported},
		{"/v{n}", `segment "v{n}" ` + notSupported},
		{"/x/*/y", `segment "*" ` + notSupported},
		{"/*/*", `segment "*" ` + notSupported},
		{"/{a.b}", `segment "{a.b}" ` + notSupported},
		{"/{}", `segment "{}" ` + notSupported},
		{"/{id}/{id}", `uses the parameter {id} twice`},
		{"/a/{x}/b/{y}/c/{x}", `uses the parameter {x} twice`},
	} {
		err := SimpleWebSocketPath(tc.path)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("SimpleWebSocketPath(%q) = %v, want an error mentioning %s", tc.path, err, tc.want)
		}
	}
	// Every simple path is one the router registers (CheckWebSocketPath is
	// the last word), and several of the non-simple ones are too: "simple"
	// is the stricter rule.
	for _, registrable := range []string{"/a/{id:[0-9]+}", "/a*", "/v{n}"} {
		if err := CheckWebSocketPath(registrable); err != nil {
			t.Errorf("CheckWebSocketPath(%q) = %v", registrable, err)
		}
	}
}
