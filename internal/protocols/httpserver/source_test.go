package httpserver_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/webhook"
)

func body(t *testing.T, method, url string) string {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// Ids are only unique within a source. Two mocks with the same id from
// different sources — or with no id at all — keep their own sequence, call
// counter, webhooks and scenario patches: what is kept per mock is keyed by
// source and id, and the matched mock is the one that matched, not the
// first with its id.
func TestHTTPServer_PerMockStateIsKeyedBySourceAndID(t *testing.T) {
	hooks := make(chan string, 8)
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hooks <- r.URL.Path
	}))
	defer callback.Close()

	lit := config.NewHTTPBodyLiteral
	seq := func(a, b string) []config.HTTPResponse {
		return []config.HTTPResponse{{Status: 200, Body: lit(a)}, {Status: 200, Body: lit(b)}}
	}
	for _, id := range []string{"", "same"} {
		t.Run("id="+id, func(t *testing.T) {
			mocks := []config.HTTPMock{
				{ID: id, Source: "reg/acme/p1", Request: config.HTTPRequest{Method: "POST", Path: "/p1"},
					Sequence: seq("p1-first", "p1-second"), Webhooks: []config.Webhook{{URL: callback.URL + "/hook-p1"}}},
				{ID: id, Source: "reg/acme/p2", Request: config.HTTPRequest{Method: "POST", Path: "/p2"},
					Sequence: seq("p2-first", "p2-second")},
				{ID: id, Request: config.HTTPRequest{Method: "POST", Path: "/local"},
					Sequence: seq("local-first", "local-second")},
			}
			sc := scenarios.New([]config.Scenario{{ID: "s", Source: "reg/acme/p2", Patches: []config.MockPatch{{MockID: id, Body: "patched"}}}})
			wh := webhook.New(10)
			base := startTestServerWithWebhooksAndScenarios(t, mocks, wh, sc)

			if got := body(t, "POST", base+"/p2"); got != "p2-first" {
				t.Fatalf("/p2 answered %q, want its own sequence (p2-first)", got)
			}
			select {
			case path := <-hooks:
				t.Fatalf("a request to /p2 fired another mock's webhook (%s)", path)
			case <-time.After(300 * time.Millisecond):
			}
			if got := body(t, "POST", base+"/p1"); got != "p1-first" {
				t.Fatalf("/p1 answered %q, want p1-first: the call counter is shared", got)
			}
			select {
			case path := <-hooks:
				if path != "/hook-p1" {
					t.Fatalf("webhook path %q", path)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("/p1's webhook did not fire")
			}
			if got := body(t, "POST", base+"/local"); got != "local-first" {
				t.Fatalf("/local answered %q, want local-first", got)
			}
			if got := body(t, "POST", base+"/p2"); got != "p2-second" {
				t.Fatalf("/p2 second call answered %q", got)
			}

			// A pack's scenario patches that pack's mock only.
			sc.ActivateFrom("reg/acme/p2", "s")
			if id != "" {
				if got := body(t, "POST", base+"/p1"); got != "p1-second" {
					t.Fatalf("/p1 answered %q: patched by another pack's scenario", got)
				}
				if got := body(t, "POST", base+"/local"); got != "local-second" {
					t.Fatalf("/local answered %q: patched by a pack's scenario", got)
				}
				if got := body(t, "POST", base+"/p2"); got != "patched" {
					t.Fatalf("/p2 answered %q, want its own scenario's patch", got)
				}
			}
		})
	}
}

// A mock captured in record mode is a local one: it goes after the local
// mocks and before the packs', the order of a merged config.
func TestHTTPServer_RecordedMockGoesBeforePackMocks(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("upstream"))
	}))
	defer upstream.Close()
	seed := []config.HTTPMock{
		{ID: "local", Request: config.HTTPRequest{Method: "GET", Path: "/local"}},
		{ID: "pack-1", Source: "reg/acme/p", Request: config.HTTPRequest{Method: "GET", Path: "/p/1"}},
		{ID: "pack-2", Source: "reg/acme/p", Request: config.HTTPRequest{Method: "GET", Path: "/p/2"}},
	}
	base, srv := startRecordingServer(t, upstream.URL, "", seed)
	if got := body(t, "GET", base+"/recorded"); got != "upstream" {
		t.Fatalf("body = %q", got)
	}
	var order []string
	for _, m := range srv.GetMocks() {
		if m.Request.Path != "/" { // the test helper's readiness probe, recorded too
			order = append(order, m.Request.Path+"@"+m.Source)
		}
	}
	want := []string{"/local@", "/recorded@", "/p/1@reg/acme/p", "/p/2@reg/acme/p"}
	if len(order) != 4 || order[0] != want[0] || order[1] != want[1] || order[2] != want[2] || order[3] != want[3] {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

// A request answered in record mode is logged as matching the mock it was
// recorded as — a local one, so with no source — and a request a pack's
// mock answers as matching that pack's mock.
func TestHTTPServer_RecordModeLogsTheRecordedMock(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("upstream"))
	}))
	defer upstream.Close()
	const pack = "reg/acme/p"
	seed := []config.HTTPMock{{ID: "pack-mock", Source: pack, Request: config.HTTPRequest{Method: "GET", Path: "/p"}, Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral("from the pack")}}}
	base, srv, log := startRecordingServerWithLog(t, upstream.URL, "", seed)
	if got := body(t, "GET", base+"/recorded"); got != "upstream" {
		t.Fatalf("body = %q", got)
	}
	if got := body(t, "GET", base+"/p"); got != "from the pack" {
		t.Fatalf("/p answered %q", got)
	}
	var recordedID string
	for _, m := range srv.GetMocks() {
		if m.Request.Path == "/recorded" {
			recordedID = m.ID
		}
	}
	if recordedID == "" {
		t.Fatal("no mock was recorded for /recorded")
	}
	if got := log.EntriesByMockID("http", "", recordedID); len(got) != 1 || got[0].Path != "/recorded" || got[0].MatchedSource != "" {
		t.Fatalf("log entries for the recorded mock %q: %+v", recordedID, got)
	}
	if got := log.EntriesByMockID("http", pack, "pack-mock"); len(got) != 1 || got[0].MatchedSource != pack {
		t.Fatalf("log entries for the pack's mock: %+v", got)
	}
}
