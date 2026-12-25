package config

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestExpandHTTPMocks_CollisionKeyIncludesPathPrefix: the duplicate check of
// a body.dir expansion compares where mocks answer — path prefix included. A
// hand-written mock for the same path under a prefix answers other requests
// than the generated one and is no collision; without the prefix it is one.
func TestExpandHTTPMocks_CollisionKeyIncludesPathPrefix(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "site", "about.html"), "about")

	mocks := func(handPrefix string) []HTTPMock {
		return []HTTPMock{
			{ID: "hand-written", Request: HTTPRequest{Method: "GET", PathPrefix: handPrefix, Path: "/docs/about.html"}, Response: HTTPResponse{Status: 200, Body: NewHTTPBodyLiteral("manual")}},
			{ID: "docs", Request: HTTPRequest{Method: "GET", Path: "/docs"}, Response: HTTPResponse{Body: HTTPBody{Dir: "site"}}},
		}
	}
	out, err := ExpandHTTPMocks(mocks("/pay"), dir, true)
	if err != nil {
		t.Fatalf("a mock under /pay was taken for a duplicate of the generated /docs/about.html: %v", err)
	}
	if len(out) != 2 || out[0].Request.PathPrefix != "/pay" || out[0].Request.Path != "/docs/about.html" || out[1].Request.PathPrefix != "" || out[1].Request.Path != "/docs/about.html" {
		t.Errorf("expanded to %+v", out)
	}
	_, err = ExpandHTTPMocks(mocks(""), dir, true)
	if want := `request GET /docs/about.html conflicts with mock "hand-written"`; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("without the prefix: err = %v, want %q", err, want)
	}
	// Two hand-written mocks under the same prefix are fine, as without one.
	two := []HTTPMock{mocks("/pay")[0], mocks("/pay")[0]}
	if _, err := ExpandHTTPMocks(two, dir, true); err != nil {
		t.Errorf("two hand-written mocks on one path: %v", err)
	}
}
