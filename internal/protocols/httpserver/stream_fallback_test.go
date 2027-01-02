package httpserver_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/scenarios"
)

// streamMock is an SSE mock whose events must never appear in a response
// that fell back to a static one.
func streamMock(fault *config.MockFault) []config.HTTPMock {
	return []config.HTTPMock{{
		ID:      "sse",
		Request: config.HTTPRequest{Method: "GET", Path: "/events"},
		Response: config.HTTPResponse{
			Status:  200,
			Headers: map[string]string{"Content-Type": "text/event-stream"},
			Stream: &config.HTTPStream{
				Events: []config.HTTPStreamEvent{{Data: "streamed-event"}},
			},
		},
		Fault: fault,
	}}
}

func getEvents(t *testing.T, base string) (int, string) {
	t.Helper()
	resp, err := http.Get(base + "/events")
	if err != nil {
		t.Fatalf("GET /events: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// TestHTTPServer_Stream_FallsBackUnderScenarioPatch checks an active
// scenario patch for a streaming mock answers the patch's static response
// instead of streaming, and streaming resumes once it is deactivated.
func TestHTTPServer_Stream_FallsBackUnderScenarioPatch(t *testing.T) {
	sc := scenarios.New([]config.Scenario{
		{ID: "outage", Patches: []config.MockPatch{{MockID: "sse", Status: 503, Body: `{"error":"down"}`}}},
		{ID: "off", Patches: []config.MockPatch{{MockID: "sse", Disabled: true}}},
	})
	base := startTestServer(t, streamMock(nil), sc)

	if status, body := getEvents(t, base); status != 200 || !strings.Contains(body, "data: streamed-event") {
		t.Fatalf("without a scenario: %d %q, want the stream", status, body)
	}

	sc.Activate("outage")
	if status, body := getEvents(t, base); status != 503 || body != `{"error":"down"}` {
		t.Errorf("under a patch: %d %q, want 503 with the patch body and no events", status, body)
	}
	sc.Deactivate("outage")

	sc.Activate("off")
	if status, body := getEvents(t, base); status != 404 || strings.Contains(body, "streamed-event") {
		t.Errorf("under a disabling patch: %d %q, want 404 without events", status, body)
	}
	sc.Deactivate("off")

	if status, body := getEvents(t, base); status != 200 || !strings.Contains(body, "data: streamed-event") {
		t.Errorf("after deactivating: %d %q, want the stream again", status, body)
	}
}

// TestHTTPServer_Stream_FallsBackUnderProtocolFault checks an HTTP
// protocol fault that fires answers the fault's static response instead of
// streaming.
func TestHTTPServer_Stream_FallsBackUnderProtocolFault(t *testing.T) {
	sc := scenarios.New(nil)
	base := startTestServer(t, streamMock(nil), sc)
	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{Status: 502, Body: "bad gateway", ErrorRate: 1}})

	if status, body := getEvents(t, base); status != 502 || body != "bad gateway" {
		t.Errorf("under a protocol fault: %d %q, want 502 with the fault body and no events", status, body)
	}
}

// TestHTTPServer_Stream_FallsBackUnderMockFault checks a firing per-mock
// status_override and an exceeded per-mock rate limit each answer a static
// response instead of streaming.
func TestHTTPServer_Stream_FallsBackUnderMockFault(t *testing.T) {
	t.Run("status_override", func(t *testing.T) {
		base := startTestServer(t, streamMock(&config.MockFault{StatusOverride: 500, Body: "mock fault", ErrorRate: 1}), nil)
		if status, body := getEvents(t, base); status != 500 || body != "mock fault" {
			t.Errorf("under status_override: %d %q, want 500 with the fault body and no events", status, body)
		}
	})
	t.Run("rate_limit", func(t *testing.T) {
		base := startTestServer(t, streamMock(&config.MockFault{RateLimit: &config.RateLimitFault{RequestsPerSecond: 1, Body: "slow down"}}), nil)
		if status, body := getEvents(t, base); status != 200 || !strings.Contains(body, "data: streamed-event") {
			t.Fatalf("first call under the limit: %d %q, want the stream", status, body)
		}
		if status, body := getEvents(t, base); status != 429 || body != "slow down" {
			t.Errorf("over the limit: %d %q, want 429 with the limit body and no events", status, body)
		}
	})
}
