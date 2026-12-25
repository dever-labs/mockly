package testcontainersmockly

import (
	"context"
	"net/http"
	"testing"
	"time"

	mocklydriver "github.com/dever-labs/mockly/clients/go"
)

func TestCallHelpersSendPack(t *testing.T) {
	const enc = "pack=reg.example.com%2Facme%2Fpay"
	ctx := context.Background()
	cases := []struct {
		name string
		body string
		call func(c *MocklyContainer, o ...mocklydriver.CallOption) error
		want string
		bare string
	}{
		{"GetCalls", `{"mock_id":"m1","count":0,"calls":[]}`, func(c *MocklyContainer, o ...mocklydriver.CallOption) error {
			_, err := c.GetCalls(ctx, "m1", o...)
			return err
		}, "GET /api/calls/http/m1?" + enc, "GET /api/calls/http/m1?"},
		{"ClearCalls", `{}`, func(c *MocklyContainer, o ...mocklydriver.CallOption) error {
			return c.ClearCalls(ctx, "m1", o...)
		}, "DELETE /api/calls/http/m1?" + enc, "DELETE /api/calls/http/m1?"},
		{"WaitForCalls", `{"mock_id":"m1","count":1,"calls":[]}`, func(c *MocklyContainer, o ...mocklydriver.CallOption) error {
			_, err := c.WaitForCalls(ctx, "m1", 1, time.Second, o...)
			return err
		}, "POST /api/calls/http/m1/wait?" + enc, "POST /api/calls/http/m1/wait?"},
		{"GetLogs", `[{"id":"1","matched_id":"m1","matched_source":"reg.example.com/acme/pay"}]`, func(c *MocklyContainer, o ...mocklydriver.CallOption) error {
			logs, err := c.GetLogs(ctx, "m1", o...)
			if err == nil && logs[0].MatchedSource != "reg.example.com/acme/pay" {
				t.Errorf("MatchedSource = %q", logs[0].MatchedSource)
			}
			return err
		}, "GET /api/logs?matched_id=m1&" + enc, "GET /api/logs?matched_id=m1"},
		{"GetLogsCount", `{"count":1}`, func(c *MocklyContainer, o ...mocklydriver.CallOption) error {
			_, err := c.GetLogsCount(ctx, "m1", o...)
			return err
		}, "GET /api/logs/count?matched_id=m1&" + enc, "GET /api/logs/count?matched_id=m1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			c, _ := newTestContainer(t, func(w http.ResponseWriter, r *http.Request) {
				got = append(got, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			})
			if err := tc.call(c, InPack("reg.example.com/acme/pay")); err != nil {
				t.Fatalf("with pack: %v", err)
			}
			if err := tc.call(c); err != nil {
				t.Fatalf("without pack: %v", err)
			}
			want := []string{tc.want, tc.bare}
			if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
				t.Errorf("requests = %q, want %q", got, want)
			}
		})
	}
}

// A newer server adds fields (effective_path and source on a mock,
// near_misses on a log entry, and more later): decoding must ignore them.
func TestResponsesWithUnknownFieldsDecode(t *testing.T) {
	body := map[string]string{
		"/api/mocks/http": `[{"effective_path":"/svc/ping","source":"reg.example.com/acme/pay","future":{"id":"nested"},` +
			`"id":"m1","request":{"method":"GET","path":"/ping","x":1},"response":{"status":201,"y":[1]}}]`,
		"/api/logs": `[{"near_misses":[{"mock_id":"m2","reason":"path"}],"future":true,"id":"c1","timestamp":"t",` +
			`"protocol":"http","path":"/x","duration_ms":1,"matched_id":"m1"}]`,
	}
	c, _ := newTestContainer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body[r.URL.Path]))
	})
	ctx := context.Background()
	mocks, err := c.ListMocks(ctx)
	if err != nil || len(mocks) != 1 || mocks[0].ID != "m1" || mocks[0].Request.Path != "/ping" || mocks[0].Response.Status != 201 {
		t.Errorf("ListMocks = %+v, %v", mocks, err)
	}
	logs, err := c.GetLogs(ctx, "")
	if err != nil || len(logs) != 1 || logs[0].ID != "c1" || logs[0].MatchedID != "m1" {
		t.Errorf("GetLogs = %+v, %v", logs, err)
	}
}
