package pack_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/pack"
)

// TestPrefixRegex: a prefixed path regex must match prefix+s exactly when the
// original matched s, and nothing that doesn't start with the prefix.
func TestPrefixRegex(t *testing.T) {
	samples := []string{"", "/", "/users", "/users/42", "/users/42/x", "/USERS/42", "/x/users/42", "/a", "/b", "/ac", "/bc", "/x/bc", "/api/users/42"}
	for _, expr := range []string{
		`^/users/\d+$`,     // anchored: the usual case
		`/users/\d+`,       // unanchored: matches anywhere
		`users/\d+$`,       // anchored at the end only
		`^/a$|^/b$`,        // "^" in every alternative
		`^/a$|/b`,          // ... and in only one
		`(^/a|/b)c`,        // "^" inside a leading group
		`(?P<id>^/users)/`, // named group
		`(?i)^/users/\d+`,  // flags
		`^`,                // matches everything
		`^/users(/\d+)?$`,
	} {
		orig := regexp.MustCompile(expr)
		prefixed, err := pack.PrefixRegex("/api", expr)
		if err != nil {
			t.Errorf("%s: %v", expr, err)
			continue
		}
		re, err := regexp.Compile(prefixed)
		if err != nil {
			t.Errorf("%s -> %s does not compile: %v", expr, prefixed, err)
			continue
		}
		for _, s := range samples {
			if got, want := re.MatchString("/api"+s), orig.MatchString(s); got != want {
				t.Errorf("%s -> %s: /api%s matches = %v, but %q matched the original = %v", expr, prefixed, s, got, s, want)
			}
			if !strings.HasPrefix(s, "/api") && re.MatchString(s) {
				t.Errorf("%s -> %s still matches %q, outside the prefix", expr, prefixed, s)
			}
		}
	}

	// A "^" that has no equivalent behind a prefix is refused, not mangled.
	for _, expr := range []string{`/a^/b`, `(?m)^/a`, `(^/a)+`, `x*^/a`, `(`} {
		if got, err := pack.PrefixRegex("/api", expr); err == nil {
			t.Errorf("%s: got %s, want an error", expr, got)
		}
	}
}

// TestPrefixPathMatchesWhatItDidBefore checks every kind of path pattern the
// HTTP matcher accepts against the matcher itself.
func TestPrefixPathMatchesWhatItDidBefore(t *testing.T) {
	paths := []string{"/", "/users", "/users/42", "/users/42/orders", "/other", "/api", "/api/users/42"}
	for _, pattern := range []string{"", "*", "/users", "/users/*", "/users/{id}", "/users/*/orders", "/*", `re:^/users/\d+$`, `re:/users`} {
		prefixed, err := pack.PrefixPath("/api", pattern)
		if err != nil {
			t.Errorf("%q: %v", pattern, err)
			continue
		}
		for _, p := range paths {
			want, _ := engine.MatchPath(pattern, p)
			if got, _ := engine.MatchPath(prefixed, "/api"+p); got != want {
				t.Errorf("%q -> %q: /api%s matches = %v, but %s matched the original = %v", pattern, prefixed, p, got, p, want)
			}
			if got, _ := engine.MatchPath(prefixed, p); got && !strings.HasPrefix(p, "/api") {
				t.Errorf("%q -> %q still matches %s, outside the prefix", pattern, prefixed, p)
			}
		}
	}
	if got, err := pack.PrefixPath("/api", "users"); err == nil {
		t.Errorf(`"users": got %q, want an error`, got)
	}
}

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

func TestMergePathPrefixRejectsWhatItCannotMove(t *testing.T) {
	local := cfgYAML(t, httpCfg("8080"))
	for name, request := range map[string]string{
		"regex with a stray ^":   `path_regex: "/a^/b"`,
		"path without leading /": `path: users`,
	} {
		t.Run(name, func(t *testing.T) {
			p := packCfg(t, "a", httpCfg("8080", "      - id: odd\n        request: {method: GET, "+request+"}\n        response: {status: 200}\n"),
				func(s *pack.Spec) { s.PathPrefix = "/api" })
			_, err := pack.MergePacks(local, []pack.PackConfig{p})
			if err == nil || !strings.Contains(err.Error(), "team/a:1.0.0") || !strings.Contains(err.Error(), `"odd"`) || !strings.Contains(err.Error(), "path_prefix") {
				t.Fatalf("err = %v, want one naming the pack, the mock and path_prefix", err)
			}
		})
	}
}
