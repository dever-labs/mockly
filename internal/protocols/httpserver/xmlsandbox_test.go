package httpserver_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// An SVG or XML mock is templated without escaping (XML mocks echo request
// data on purpose), so request data reflected into one could run as script
// in a browser. Such a response is sandboxed with a Content-Security-Policy
// unless the mock sets its own; HTML (escaped, and meant to run its own
// scripts) and JSON are left alone.
func TestHTTPServer_ScriptableXMLIsSandboxed(t *testing.T) {
	mock := func(id, path, ct string, extra map[string]string) config.HTTPMock {
		h := map[string]string{"Content-Type": ct}
		for k, v := range extra {
			h[k] = v
		}
		return config.HTTPMock{
			ID:       id,
			Request:  config.HTTPRequest{Method: "GET", Path: path},
			Response: config.HTTPResponse{Status: 200, Headers: h, Body: config.NewHTTPBodyLiteral(`<svg xmlns="http://www.w3.org/2000/svg"><text>{{ .request.query.q }}</text></svg>`)},
		}
	}
	mocks := []config.HTTPMock{
		mock("svg", "/svg", "image/svg+xml", nil),
		mock("xml", "/xml", "application/xml; charset=utf-8", nil),
		mock("soap", "/soap", "application/soap+xml", nil),
		mock("own", "/own", "image/svg+xml", map[string]string{"Content-Security-Policy": "default-src 'none'"}),
		mock("html", "/html", "text/html", nil),
		mock("xhtml", "/xhtml", "application/xhtml+xml", nil),
		mock("json", "/json", "application/json", nil),
		// Malformed: a browser ignores a parameter it can't parse, and
		// splits the header on commas; either way it renders SVG or XML.
		mock("bad-param", "/bad-param", "image/svg+xml; charset", nil),
		mock("empty-params", "/empty-params", "Application/XML;;", nil),
		mock("open-quote", "/open-quote", `text/xml; a="`, nil),
		mock("comma", "/comma", "text/html, image/svg+xml", nil),
		mock("trailing-comma", "/trailing-comma", "image/svg+xml,", nil),
		mock("xhtml-bad-param", "/xhtml-bad-param", "application/xhtml+xml; charset", nil),
		mock("html-comma", "/html-comma", "text/html,", nil),
	}
	base := startTestServer(t, mocks, nil)
	q := "?q=" + url.QueryEscape(`<script>alert(1)</script>`)
	for path, want := range map[string]string{
		"/svg": "sandbox", "/xml": "sandbox", "/soap": "sandbox",
		"/own": "default-src 'none'", "/html": "", "/xhtml": "", "/json": "",
		"/bad-param": "sandbox", "/empty-params": "sandbox", "/open-quote": "sandbox",
		"/comma": "sandbox", "/trailing-comma": "sandbox",
		"/xhtml-bad-param": "", "/html-comma": "",
	} {
		resp, err := http.Get(base + path + q)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get("Content-Security-Policy"); got != want {
			t.Errorf("%s: Content-Security-Policy = %q, want %q", path, got, want)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: no nosniff", path)
		}
	}
}
