package config

import (
	"strings"
	"testing"
)

func TestCheckPathPrefix(t *testing.T) {
	for _, ok := range []string{"/pay", "/api/v2", "/a.b", "/A-b_c~d/9", "/..."} {
		if err := CheckPathPrefix(ok); err != nil {
			t.Errorf("CheckPathPrefix(%q) = %v, want it accepted", ok, err)
		}
	}
	for bad, want := range map[string]string{
		"":          `must start with "/"`,
		"pay":       `must start with "/"`,
		"/":         `must not end with "/"`,
		"/pay/":     `must not end with "/"`,
		"//pay":     "empty segment",
		"/pay//v2":  "empty segment",
		"/.":        `"." segment`,
		"/pay/..":   `".." segment`,
		"/../etc":   `".." segment`,
		"/*":        `contains "*"`,
		"/pay/*":    `contains "*"`,
		"/{t}":      `contains "{"`,
		"/pay v2":   `contains " "`,
		"/pay?x=1":  `contains "?"`,
		"/pay#frag": `contains "#"`,
		"/re:x":     `contains ":"`,
		"/p%61y":    `contains "%"`,
		"/päy":      `contains "ä"`,
		"/pay\\v2":  `contains "\\"`,
	} {
		err := CheckPathPrefix(bad)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "literal path segments") {
			t.Errorf("CheckPathPrefix(%q) = %v, want an error mentioning %s and the rule", bad, err, want)
		}
	}
}

func TestDisplayPath(t *testing.T) {
	for _, tc := range []struct{ prefix, path, regex, want string }{
		// Without a prefix: the pattern as written.
		{"", "/users/{id}", "", "/users/{id}"},
		{"", "/", "", "/"},
		{"", "/x/*", "", "/x/*"},
		{"", "re:^/x$", "", "re:^/x$"},
		{"", "", "^/x$", "re:^/x$"},
		{"", "/ignored", "^/x$", "re:^/x$"}, // path_regex wins over path
		{"", "*", "", "*"},
		{"", "", "", "*"}, // an empty pattern matches everything: not shown as nothing
		// Under a prefix.
		{"/pay", "/users/{id}", "", "/pay/users/{id}"},
		{"/pay", "/x/*", "", "/pay/x/*"},
		{"/pay", "/*", "", "/pay/*"},
		{"/pay", "/a/*/b", "", "/pay/a/*/b"},
		{"/pay", "/", "", "/pay"},
		{"/pay", "", "", "/pay/*"},
		{"/pay", "*", "", "/pay/*"}, // never "/pay*": "/payments" is outside the prefix
		{"/pay", "re:^/x$", "", "/pay + re:^/x$"},
		{"/pay", "", "/status$", "/pay + re:/status$"},
		{"/pay", "/ignored", "/status$", "/pay + re:/status$"},
		// No leading "/": what follows a prefix always has one, so such a
		// pattern is not glued on ("/payusers" would be another path).
		{"/pay", "users", "", "/pay + users"},
		{"/pay", "*/x", "", "/pay + */x"},
		{"/api/v2", "/x", "", "/api/v2/x"},
	} {
		r := HTTPRequest{PathPrefix: tc.prefix, Path: tc.path, PathRegex: tc.regex}
		if got := r.DisplayPath(); got != tc.want {
			t.Errorf("DisplayPath(%q, %q, %q) = %q, want %q", tc.prefix, tc.path, tc.regex, got, tc.want)
		}
		c := CoAPMock{PathPrefix: tc.prefix, Path: tc.path, PathRegex: tc.regex}
		if got := c.DisplayPath(); got != tc.want {
			t.Errorf("CoAP DisplayPath = %q, want %q", got, tc.want)
		}
	}
}

// TestValidateWebSocketPath is the regression test for a WebSocket mock
// without a usable path passing validation and then panicking the router at
// startup ("chi: routing pattern must begin with '/'").
func TestValidateWebSocketPath(t *testing.T) {
	ws := func(enabled bool, path string) *Config {
		return &Config{Protocols: ProtocolsConfig{WebSocket: &WebSocketConfig{Enabled: enabled, Port: 8081, Mocks: []WebSocketMock{{ID: "chat", Path: path}}}}}
	}
	for _, path := range []string{"", "ws", "*"} {
		errs := Validate(ws(true, path))
		if len(errs) != 1 || !strings.Contains(errs[0].Error(), `protocols.websocket.mocks[0] ("chat")`) || !strings.Contains(errs[0].Error(), `must start with "/"`) {
			t.Errorf("path %q: errs = %v, want it rejected", path, errs)
		}
	}
	if errs := Validate(ws(true, "/ws")); len(errs) != 0 {
		t.Errorf("a valid path was rejected: %v", errs)
	}
	if errs := Validate(ws(false, "")); len(errs) != 0 {
		t.Errorf("a disabled server's mocks were validated: %v", errs)
	}
}
