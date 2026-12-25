package httpserver_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// A mock with a path prefix (a pack's mock under its packs: entry's
// path_prefix) answers under that prefix only. These tests pin the two
// places besides the matcher that look at a mock's path.

// TestHTTPServer_NTLM_HonoursPathPrefix: the NTLM pre-flight only takes over
// a request the NTLM mock could answer — under its prefix, not on the same
// path outside it.
func TestHTTPServer_NTLM_HonoursPathPrefix(t *testing.T) {
	mocks := []config.HTTPMock{
		{
			ID:       "pack-ntlm",
			Source:   "reg.example/team/pay",
			Request:  config.HTTPRequest{Method: "GET", PathPrefix: "/pay", Path: "/ntlm", Auth: &config.HTTPAuth{Type: "ntlm"}},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("pack")},
		},
		{
			ID:       "local-open",
			Request:  config.HTTPRequest{Method: "GET", Path: "/ntlm"},
			Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("local")},
		},
	}
	base := startTestServer(t, mocks, nil)

	// Outside the prefix: the local mock, no NTLM challenge.
	resp, err := http.Get(base + "/ntlm")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("WWW-Authenticate") != "" {
		t.Errorf("GET /ntlm = %d (WWW-Authenticate %q), want the local mock's 200: the pack's NTLM mock only answers under /pay", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	if got := body(t, "GET", base+"/ntlm"); got != "local" {
		t.Errorf("GET /ntlm body = %q, want local", got)
	}

	// Under the prefix: the handshake starts.
	resp, err = http.Get(base + "/pay/ntlm")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 401 || resp.Header.Get("WWW-Authenticate") != "NTLM" {
		t.Errorf("GET /pay/ntlm = %d (WWW-Authenticate %q), want 401 and an NTLM challenge", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
}

// TestHTTPServer_RecordMode_PrefixedMockIsNotTheRecordedOne: a recorded
// mock for GET /widgets/42 is not "already there" because a mock for the
// same path under a prefix exists — that one answers /pay/widgets/42.
func TestHTTPServer_RecordMode_PrefixedMockIsNotTheRecordedOne(t *testing.T) {
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/widgets/42" {
			hits.Add(1)
			_, _ = w.Write([]byte("upstream"))
		}
	}))
	defer upstream.Close()

	seed := []config.HTTPMock{{
		ID:       "prefixed",
		Request:  config.HTTPRequest{Method: "GET", PathPrefix: "/pay", Path: "/widgets/42"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("prefixed")},
	}}
	base, srv := startRecordingServer(t, upstream.URL, "", seed)

	if got := body(t, "GET", base+"/pay/widgets/42"); got != "prefixed" {
		t.Fatalf("GET /pay/widgets/42 = %q, want the prefixed mock", got)
	}
	for i := 0; i < 2; i++ {
		if got := body(t, "GET", base+"/widgets/42"); got != "upstream" {
			t.Fatalf("GET /widgets/42 = %q, want the upstream's (recorded) response", got)
		}
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("the upstream was asked %d times, want once: the second request replays the recording", n)
	}
	// (The readiness probe of the test helper records "/" as well.)
	var prefixed, recorded int
	for _, m := range srv.GetMocks() {
		switch {
		case m.Request.Path != "/widgets/42":
		case m.Request.PathPrefix == "/pay" && m.ID == "prefixed":
			prefixed++
		case m.Request.PathPrefix == "":
			recorded++
		}
	}
	if prefixed != 1 || recorded != 1 {
		t.Errorf("mocks after recording = %+v, want the prefixed mock and one recorded mock for /widgets/42 without a prefix", srv.GetMocks())
	}
}
