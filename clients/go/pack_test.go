package mocklydriver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// recordingServer answers every request with body and records the
// method, path and raw query of each.
func recordingServer(t *testing.T, body string) (*httptest.Server, *[]string) {
	t.Helper()
	var got []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.Close)
	return ts, &got
}

func TestCallHelpersSendPack(t *testing.T) {
	const pack = "reg.example.com/acme/pay"
	const enc = "pack=reg.example.com%2Facme%2Fpay"
	cases := []struct {
		name string
		call func(s *Server, opts ...CallOption) error
		want string
		bare string
	}{
		{"GetCalls", func(s *Server, o ...CallOption) error { _, err := s.GetCalls("m1", o...); return err },
			"GET /api/calls/http/m1?" + enc, "GET /api/calls/http/m1?"},
		{"ClearCalls", func(s *Server, o ...CallOption) error { return s.ClearCalls("m1", o...) },
			"DELETE /api/calls/http/m1?" + enc, "DELETE /api/calls/http/m1?"},
		{"WaitForCalls", func(s *Server, o ...CallOption) error {
			_, err := s.WaitForCalls("m1", 1, time.Second, o...)
			return err
		},
			"POST /api/calls/http/m1/wait?" + enc, "POST /api/calls/http/m1/wait?"},
		{"GetLogs", func(s *Server, o ...CallOption) error { _, err := s.GetLogs("m1", o...); return err },
			"GET /api/logs?matched_id=m1&" + enc, "GET /api/logs?matched_id=m1"},
		{"GetLogsCount", func(s *Server, o ...CallOption) error { _, err := s.GetLogsCount("m1", o...); return err },
			"GET /api/logs/count?matched_id=m1&" + enc, "GET /api/logs/count?matched_id=m1"},
		{"GetScenario", func(s *Server, o ...CallOption) error { _, err := s.GetScenario("sc1", o...); return err },
			"GET /api/scenarios/sc1?" + enc, "GET /api/scenarios/sc1?"},
		{"ActivateScenario", func(s *Server, o ...CallOption) error { return s.ActivateScenario("sc1", o...) },
			"POST /api/scenarios/sc1/activate?" + enc, "POST /api/scenarios/sc1/activate?"},
		{"DeactivateScenario", func(s *Server, o ...CallOption) error { return s.DeactivateScenario("sc1", o...) },
			"POST /api/scenarios/sc1/deactivate?" + enc, "POST /api/scenarios/sc1/deactivate?"},
		{"GetState", func(s *Server, o ...CallOption) error { _, err := s.GetState(o...); return err },
			"GET /api/state?" + enc, "GET /api/state?"},
		{"SetState", func(s *Server, o ...CallOption) error {
			_, err := s.SetState(map[string]string{"k": "v"}, o...)
			return err
		},
			"POST /api/state?" + enc, "POST /api/state?"},
		{"DeleteState", func(s *Server, o ...CallOption) error { return s.DeleteState("k", o...) },
			"DELETE /api/state/k?" + enc, "DELETE /api/state/k?"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"mock_id":"m1","count":1,"calls":[]}`
			switch tc.name {
			case "GetLogs":
				body = `[]`
			case "GetScenario":
				body = `{"id":"sc1","name":"sc1","patches":[]}`
			case "GetState", "SetState", "DeleteState":
				body = `{}`
			}
			ts, got := recordingServer(t, body)
			s := newTestServer(t, ts.URL)
			if err := tc.call(s, InPack(pack)); err != nil {
				t.Fatalf("with pack: %v", err)
			}
			if err := tc.call(s); err != nil {
				t.Fatalf("without pack: %v", err)
			}
			if err := tc.call(s, InPack("")); err != nil {
				t.Fatalf("with empty pack: %v", err)
			}
			want := []string{tc.want, tc.bare, tc.bare}
			if len(*got) != 3 {
				t.Fatalf("requests = %v, want %v", *got, want)
			}
			for i := range want {
				if (*got)[i] != want[i] {
					t.Errorf("request %d = %q, want %q", i, (*got)[i], want[i])
				}
			}
		})
	}
}

// TestIDsArePathEscaped checks that an id holding "/", "?" or "%" stays one
// path segment, as encodeURIComponent would leave it.
func TestIDsArePathEscaped(t *testing.T) {
	var got []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.EscapedPath())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"mock_id":"x","count":0,"calls":[]}`))
	}))
	t.Cleanup(ts.Close)
	s := newTestServer(t, ts.URL)
	const id = "a/b?c%d"
	const esc = "a%2Fb%3Fc%25d"
	_ = s.DeleteMock(id)
	_ = s.ActivateScenario(id)
	_ = s.DeactivateScenario(id)
	_, _ = s.GetCalls(id)
	_ = s.ClearCalls(id)
	_, _ = s.WaitForCalls(id, 1, time.Second)
	want := []string{
		"DELETE /api/mocks/http/" + esc,
		"POST /api/scenarios/" + esc + "/activate",
		"POST /api/scenarios/" + esc + "/deactivate",
		"GET /api/calls/http/" + esc,
		"DELETE /api/calls/http/" + esc,
		"POST /api/calls/http/" + esc + "/wait",
	}
	if len(got) != len(want) {
		t.Fatalf("requests = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("request %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestCallEntryDecodesMatchedSource(t *testing.T) {
	var e CallEntry
	if err := json.Unmarshal([]byte(`{"id":"1","matched_id":"m1","matched_source":"reg.example.com/acme/pay"}`), &e); err != nil {
		t.Fatal(err)
	}
	if e.MatchedSource != "reg.example.com/acme/pay" {
		t.Errorf("MatchedSource = %q", e.MatchedSource)
	}
}

// A newer server adds fields (effective_path and source on a mock,
// near_misses on a log entry, and more later): decoding must ignore them.
const (
	mockWithUnknownFields = `[{"effective_path":"/svc/ping","source":"reg.example.com/acme/pay",` +
		`"future":{"id":"nested"},"id":"m1","request":{"method":"GET","path":"/ping","x":1},` +
		`"response":{"status":201,"y":[1]}}]`
	entryWithUnknownFields = `[{"near_misses":[{"mock_id":"m2","reason":"path"}],"future":true,` +
		`"id":"c1","timestamp":"t","protocol":"http","path":"/x","duration_ms":1,"matched_id":"m1"}]`
)

func TestResponsesWithUnknownFieldsDecode(t *testing.T) {
	ts, _ := recordingServer(t, mockWithUnknownFields)
	mocks, err := newTestServer(t, ts.URL).ListMocks()
	if err != nil {
		t.Fatalf("ListMocks: %v", err)
	}
	if len(mocks) != 1 || mocks[0].ID != "m1" || mocks[0].Request.Path != "/ping" || mocks[0].Response.Status != 201 {
		t.Errorf("mocks = %+v", mocks)
	}

	ts, _ = recordingServer(t, entryWithUnknownFields)
	logs, err := newTestServer(t, ts.URL).GetLogs("")
	if err != nil {
		t.Fatalf("GetLogs: %v", err)
	}
	if len(logs) != 1 || logs[0].ID != "c1" || logs[0].MatchedID != "m1" {
		t.Errorf("logs = %+v", logs)
	}
}
