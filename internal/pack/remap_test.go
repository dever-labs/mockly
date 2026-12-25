package pack_test

import (
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/pack"
)

// TestMergePathPrefixCoversEveryPathKind is the regression test for
// path_prefix only moving literal paths: "re:" paths became unmatchable
// literals, match-all paths became exact or one-segment matches, and
// path_regex mocks kept answering outside the prefix. It routes requests
// through the real matcher.
func TestMergePathPrefixCoversEveryPathKind(t *testing.T) {
	mock := func(id, request string) string {
		return "      - id: " + id + "\n        request: {method: GET, " + request + "}\n        response: {status: 200}\n"
	}
	local := cfgYAML(t, httpCfg("8080", httpMock("local", "/local", "l")))
	p := packCfg(t, "a", httpCfg("8080",
		mock("literal", `path: /users`),
		mock("re-path", `path: "re:^/users/\\d+$"`),
		mock("path-regex", `path_regex: "^/orders/\\d+$"`),
		mock("unanchored", `path_regex: "/search"`),
		mock("wildcard", `path: "/files/*"`),
		mock("match-all", `path: "*"`),
	), func(s *pack.Spec) { s.PathPrefix = "/api" })
	if _, err := pack.MergePacks(local, []pack.PackConfig{p}); err != nil {
		t.Fatal(err)
	}
	if errs := config.Validate(local); len(errs) > 0 {
		t.Fatalf("merged config invalid: %v", errs)
	}
	for path, want := range map[string]string{
		"/local":           "local",
		"/api/users":       "literal",
		"/api/users/42":    "re-path",
		"/api/orders/7":    "path-regex",
		"/api/x/search":    "unanchored",
		"/api/files/a/b":   "wildcard",
		"/api/anything":    "match-all",
		"/api":             "match-all",
		"/users":           "",
		"/users/42":        "",
		"/orders/7":        "",
		"/x/search":        "",
		"/files/a":         "",
		"/anything":        "",
		"/apiusers":        "",
		"/api/users/42/x":  "match-all",
		"/v2/api/orders/7": "",
	} {
		res, ok := engine.HTTPMatch(local.Protocols.HTTP.Mocks, "GET", path, nil, nil, "", nil)
		if got := res.MockID; got != want || ok != (want != "") {
			t.Errorf("GET %s served by %q, want %q", path, got, want)
		}
	}
}

// TestMergePathPrefixNeverLeaksIntoSiblingPrefixes is the regression test for
// regex mocks under path_prefix answering in sibling prefixes: pack A under
// /pay with path_regex "/status$" was rewritten to a regex that also matched
// /payments/status and /payroll/internal/status.
func TestMergePathPrefixNeverLeaksIntoSiblingPrefixes(t *testing.T) {
	mock := func(id, request string) string {
		return "      - id: " + id + "\n        request: {method: GET, " + request + "}\n        response: {status: 200}\n"
	}
	local := cfgYAML(t, httpCfg("8080"))
	a := packCfg(t, "a", httpCfg("8080",
		mock("a-status", `path_regex: "/status$"`),
		mock("a-boundary", `path_regex: "\\bledger"`),
		mock("a-param", `path: "/{id}/detail"`),
	), func(s *pack.Spec) { s.PathPrefix = "/pay" })
	b := packCfg(t, "b", httpCfg("8080", mock("b-all", `path: "*"`)), func(s *pack.Spec) { s.PathPrefix = "/payments" })
	c := packCfg(t, "c", httpCfg("8080", mock("c-users", `path: /users`)), func(s *pack.Spec) { s.PathPrefix = "/api" })
	d := packCfg(t, "d", httpCfg("8080", mock("d-users", `path: /users`)), func(s *pack.Spec) { s.PathPrefix = "/api-v2" })
	mustMerge(t, local, a, b, c, d)

	for path, want := range map[string]string{
		"/pay/status":              "a-status",
		"/pay/internal/status":     "a-status",
		"/payments/status":         "b-all",
		"/payments":                "b-all",
		"/payroll/internal/status": "",
		"/status":                  "",
		"/pay/ledger":              "a-boundary",
		"/payledger":               "",
		"/pay/7/detail":            "a-param",
		"/payments/7/detail":       "b-all",
		"/api/users":               "c-users",
		"/api-v2/users":            "d-users",
		"/apiusers":                "",
		"/api/users/x":             "",
	} {
		res, ok := engine.HTTPMatch(local.Protocols.HTTP.Mocks, "GET", path, nil, nil, "", nil)
		if got := res.MockID; got != want || ok != (want != "") {
			t.Errorf("GET %s served by %q, want %q", path, got, want)
		}
	}
}
