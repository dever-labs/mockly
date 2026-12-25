package engine

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// prefixCase is one mock path as written in a config: a path pattern or a
// path_regex.
type prefixCase struct{ pattern, regex string }

func (c prefixCase) String() string {
	if c.regex != "" {
		return "path_regex " + c.regex
	}
	return fmt.Sprintf("path %q", c.pattern)
}

// specMatch is the definition MatchRequestPath has to meet, written the long
// way round: a prefixed mock matches P iff P is prefix+p for some p the
// unprefixed mock matches — where p starts at a segment boundary — or P is
// the prefix itself and the unprefixed mock matches "/".
func specMatch(prefix string, c prefixCase, path string) bool {
	unprefixed := func(p string) bool {
		ok, _ := MatchRequestPath("", c.pattern, c.regex, p)
		return ok
	}
	if prefix == "" {
		return unprefixed(path)
	}
	if path == prefix {
		return unprefixed("/")
	}
	for i := 0; i <= len(path); i++ {
		if p := path[i:]; path[:i] == prefix && strings.HasPrefix(p, "/") && unprefixed(p) {
			return true
		}
	}
	return false
}

// TestMatchRequestPathPrefixProperty checks the real matcher against
// specMatch for every kind of path a mock can have (literal, {param}, "*"
// segment, "/*" suffix, match-all, "re:" and path_regex — anchored, not
// anchored, and starting with a word-boundary assertion) under prefixes that
// are each other's string- and segment-prefixes, on paths inside the prefix,
// in sibling prefixes and outside any.
func TestMatchRequestPathPrefixProperty(t *testing.T) {
	cases := []prefixCase{
		{pattern: ""}, {pattern: "*"}, {pattern: "/"}, {pattern: "/*"},
		{pattern: "/status"}, {pattern: "/users/42"}, {pattern: "/users/{id}"}, {pattern: "/users/*/orders"},
		{pattern: "/users/*"}, {pattern: "/{a}"}, {pattern: "/{a}/{b}"}, {pattern: "/*/status"},
		{pattern: "re:^/users/\\d+$"}, {pattern: "re:/status$"}, {pattern: "re:^/"}, {pattern: "re:status"},
		{pattern: `re:\bstatus`}, {pattern: `re:\Bstatus`}, {pattern: "re:^$"}, {pattern: "re:.*"},
		{regex: "^/users/\\d+$"}, {regex: "/status$"}, {regex: "^/status$"}, {regex: `\b/status`},
		{regex: `\Bpay`}, {regex: "(?m)^/status"}, {regex: "^/pay"}, {regex: "ments/status"},
		{regex: "^/(a|b)$"}, {regex: "^/a|/b$"},
	}
	prefixes := []string{"", "/pay", "/payments", "/pay/v2", "/api", "/api-v2", "/api/v2", "/a", "/a.b"}
	tails := []string{
		"", "/", "/status", "/users/42", "/users/x", "/users/42/orders", "/users", "/users/", "/a", "/b", "/a/b",
		"/internal/status", "/status/", "/pay", "/payments/status", "status", "/x/status",
	}
	var paths []string
	for _, pre := range append(prefixes, "/payroll", "/apiv2", "/pa", "/ap", "/pay-v2", "/v2", "/aXb") {
		for _, tail := range tails {
			paths = append(paths, pre+tail)
		}
	}
	// And some noise, built from the same alphabet.
	rng := rand.New(rand.NewSource(1))
	parts := []string{"/", "pay", "payments", "api", "api-v2", "v2", "status", "users", "42", "a", "b", "-", "."}
	for i := 0; i < 400; i++ {
		p := "/"
		for n := rng.Intn(6); n > 0; n-- {
			p += parts[rng.Intn(len(parts))]
		}
		paths = append(paths, p)
	}

	checked, matched := 0, 0
	for _, c := range cases {
		for _, prefix := range prefixes {
			for _, path := range paths {
				got, _ := MatchRequestPath(prefix, c.pattern, c.regex, path)
				want := specMatch(prefix, c, path)
				if got != want {
					t.Errorf("prefix %q, %s, request %q: matched = %v, want %v", prefix, c, path, got, want)
				}
				// Whatever the pattern, nothing outside the prefix matches.
				if got && prefix != "" && path != prefix && !strings.HasPrefix(path, prefix+"/") {
					t.Errorf("prefix %q, %s: matched %q, which is outside the prefix", prefix, c, path)
				}
				checked++
				if got {
					matched++
				}
			}
		}
	}
	if matched < checked/50 || matched > checked/2 {
		t.Fatalf("%d of %d combinations matched: the test data no longer exercises both outcomes", matched, checked)
	}
}

// TestMatchRequestPathSiblingPrefixes spells out the cases the regex-rewriting
// approach got wrong: a pattern under "/pay" answering in "/payments" or
// "/payroll", and assertions at the start of an unanchored regex changing
// meaning once a prefix is in front.
func TestMatchRequestPathSiblingPrefixes(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		c      prefixCase
		path   string
		want   bool
	}{
		{"/pay", prefixCase{regex: "/status$"}, "/pay/status", true},
		{"/pay", prefixCase{regex: "/status$"}, "/pay/internal/status", true},
		{"/pay", prefixCase{regex: "/status$"}, "/payments/status", false},
		{"/pay", prefixCase{regex: "/status$"}, "/payroll/internal/status", false},
		{"/pay", prefixCase{regex: "/status$"}, "/status", false},
		{"/pay", prefixCase{pattern: "re:/status$"}, "/payments/status", false},
		{"/pay", prefixCase{pattern: "*"}, "/payments", false},
		{"/pay", prefixCase{pattern: "*"}, "/pay", true},
		{"/pay", prefixCase{pattern: "*"}, "/pay/anything/at/all", true},
		{"/pay", prefixCase{pattern: ""}, "/pay-v2/x", false},
		{"/pay", prefixCase{pattern: "/*"}, "/payments/x", false},
		{"/pay", prefixCase{pattern: "/{id}"}, "/payments", false},
		{"/pay", prefixCase{pattern: "/{id}"}, "/pay/7", true},
		{"/api", prefixCase{pattern: "/users"}, "/api-v2/users", false},
		{"/api", prefixCase{pattern: "/users"}, "/api/users", true},
		{"/api", prefixCase{regex: "users"}, "/api-v2/users", false},
		{"/api", prefixCase{regex: "users"}, "/apiusers", false},
		// "\b" is judged in what follows the prefix, as the pack wrote it:
		// "ments" starts at a word boundary there.
		{"/pay", prefixCase{regex: `\bments`}, "/pay/ments", true},
		{"/pay", prefixCase{regex: `\bments`}, "/payments", false},
		{"/pay", prefixCase{regex: `\Bments`}, "/pay/payments", true},
		{"/pay", prefixCase{regex: `\Bments`}, "/pay/ments", false},
		{"/pay", prefixCase{regex: "^/$"}, "/pay", true},
		{"/pay", prefixCase{regex: "^/$"}, "/pay/", true},
		{"/pay", prefixCase{pattern: "/"}, "/pay", true},
	} {
		if got, _ := MatchRequestPath(tc.prefix, tc.c.pattern, tc.c.regex, tc.path); got != tc.want {
			t.Errorf("prefix %q, %s, request %q: matched = %v, want %v", tc.prefix, tc.c, tc.path, got, tc.want)
		}
	}
}

// TestHTTPMatchHonoursPathPrefix: the prefix is applied by HTTPMatch itself
// (and reported by HTTPDiagnose), and path parameters are captured from what
// follows it.
func TestHTTPMatchHonoursPathPrefix(t *testing.T) {
	mocks := []config.HTTPMock{
		{ID: "status", Request: config.HTTPRequest{Method: "GET", PathPrefix: "/pay", PathRegex: "/status$"}},
		{ID: "user", Request: config.HTTPRequest{Method: "GET", PathPrefix: "/pay", Path: "/users/{id}"}},
	}
	for path, want := range map[string]string{
		"/pay/status":      "status",
		"/payments/status": "",
		"/status":          "",
		"/pay/users/7":     "user",
		"/users/7":         "",
	} {
		res, ok := HTTPMatch(mocks, "GET", path, nil, nil, "", nil)
		if res.MockID != want || ok != (want != "") {
			t.Errorf("GET %s served by %q, want %q", path, res.MockID, want)
		}
		if want == "user" && res.PathParams["id"] != "7" {
			t.Errorf("GET %s: path params = %v", path, res.PathParams)
		}
	}
	misses := HTTPDiagnose(mocks, "GET", "/payments/status", nil, nil, "", nil)
	if len(misses) == 0 || !strings.Contains(fmt.Sprint(misses), `under path prefix \"/pay\"`) && !strings.Contains(fmt.Sprint(misses), `under path prefix "/pay"`) {
		t.Errorf("diagnosis %v does not mention the prefix", misses)
	}
}
