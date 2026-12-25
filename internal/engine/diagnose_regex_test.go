package engine

import (
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// TestHTTPDiagnose_NamesThePathRegex: a near miss on a path_regex mock says
// so, with the regex — not `path ""`, the pattern such a mock does not have.
func TestHTTPDiagnose_NamesThePathRegex(t *testing.T) {
	mocks := []config.HTTPMock{
		{ID: "re", Request: config.HTTPRequest{Method: "GET", PathRegex: `^/users/\d+$`}},
		{ID: "re-prefixed", Request: config.HTTPRequest{Method: "GET", PathPrefix: "/pay", PathRegex: `^/users/\d+$`}},
		{ID: "plain", Request: config.HTTPRequest{Method: "GET", Path: "/users/{id}/x"}},
	}
	want := map[string]string{
		"re":          `path_regex "^/users/\\d+$" did not match "/pay/users/abc"`,
		"re-prefixed": `path_regex "^/users/\\d+$" (under path prefix "/pay") did not match "/pay/users/abc"`,
		"plain":       `path "/users/{id}/x" did not match "/pay/users/abc"`,
	}
	misses := HTTPDiagnose(mocks, "GET", "/pay/users/abc", nil, nil, "", nil)
	if len(misses) != len(want) {
		t.Fatalf("near misses = %+v, want one per mock", misses)
	}
	for _, m := range misses {
		if m.Reason != want[m.MockID] {
			t.Errorf("mock %q: reason = %s\nwant %s", m.MockID, m.Reason, want[m.MockID])
		}
	}
}
