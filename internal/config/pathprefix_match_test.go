package config_test

import (
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
)

// DisplayPath must not mislead: wherever it shows a single path pattern (no
// " + "), that pattern, read as a mock's path without any prefix, has to
// match exactly the request paths the mock itself matches.
func TestDisplayPathMatchesWhatTheMockMatches(t *testing.T) {
	probes := []string{
		"/", "/pay", "/pay/", "/pay/x", "/pay/x/y", "/pay/users/42", "/pay/users/42/z",
		"/payments", "/pay-v2", "/payusers", "/payx", "/pay*", "/x", "/x/y", "/users/42", "/users",
		"/pay/a/1/b", "/pay/status", "/status",
	}
	for _, prefix := range []string{"", "/pay"} {
		for _, pattern := range []string{"", "*", "/", "/x", "/x/*", "/*", "/users/{id}", "/a/*/b", "users", "x", "*/x", "re:^/status$"} {
			for _, regex := range []string{"", "^/status$"} {
				shown := config.HTTPRequest{PathPrefix: prefix, Path: pattern, PathRegex: regex}.DisplayPath()
				if shown == "" {
					t.Errorf("prefix %q pattern %q regex %q is shown as nothing", prefix, pattern, regex)
				}
				if coap := (config.CoAPMock{PathPrefix: prefix, Path: pattern, PathRegex: regex}).DisplayPath(); coap != shown {
					t.Errorf("CoAP shows %q, HTTP %q", coap, shown)
				}
				if strings.Contains(shown, " + ") {
					// Prefix and pattern side by side: the prefix must be
					// the mock's, and the mock must match nothing outside it.
					if !strings.HasPrefix(shown, prefix+" + ") || prefix == "" {
						t.Errorf("prefix %q pattern %q regex %q is shown as %q", prefix, pattern, regex, shown)
					}
					continue
				}
				for _, p := range probes {
					mock, _ := engine.MatchRequestPath(prefix, pattern, regex, p)
					display, _ := engine.MatchPath(shown, p)
					if prefix != "" && pattern == "/" && regex == "" && p == prefix+"/" {
						// The one documented difference: a pack's "/" under
						// "/pay" is shown as "/pay" and also answers "/pay/".
						if !mock {
							t.Errorf("prefix %q pattern %q: expected the mock to match %q", prefix, pattern, p)
						}
						continue
					}
					if mock != display {
						t.Errorf("prefix %q pattern %q regex %q is shown as %q, which matches %q: %v — but the mock matches it: %v",
							prefix, pattern, regex, shown, p, display, mock)
					}
				}
			}
		}
	}
}
