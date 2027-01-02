//go:build integration

package mocklydriver

// Smoke test of the driver against a real mockly binary (the unit tests use
// the test binary as a fake): start, add a mock, hit it, read its calls,
// activate a scenario, set and clear a fault, reset and stop. Needs
// MOCKLY_BINARY (go build -o /tmp/mockly ./cmd/mockly from the repo root),
// the variable every SDK's smoke test reads; run with go test -tags
// integration.

import (
	"net/http"
	"os"
	"testing"
	"time"
)

func TestIntegration_RealBinarySmoke(t *testing.T) {
	bin := os.Getenv("MOCKLY_BINARY")
	if bin == "" {
		t.Skip("MOCKLY_BINARY not set")
	}
	t.Setenv("MOCKLY_BINARY_PATH", bin)
	status := func(n int) *int { return &n }
	body := func(s string) *string { return &s }

	s, err := Create(Options{Scenarios: []Scenario{{
		ID: "from-config", Name: "From config",
		Patches: []ScenarioPatch{{MockID: "hello", Status: status(201), Body: body("configured")}},
	}}})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = s.Stop() })

	if err := s.AddMock(Mock{
		ID:       "hello",
		Request:  MockRequest{Method: http.MethodGet, Path: "/hello"},
		Response: MockResponse{Status: 200, Body: "hi"},
	}); err != nil {
		t.Fatalf("AddMock: %v", err)
	}
	if code, got := httpGet(t, s.HTTPBase+"/hello"); code != 200 || got != "hi" {
		t.Fatalf("GET /hello = %d %q, want 200 \"hi\"", code, got)
	}

	calls, err := s.GetCalls("hello")
	if err != nil || calls.Count != 1 || len(calls.Calls) != 1 || calls.Calls[0].Path != "/hello" {
		t.Fatalf("GetCalls = %+v, %v; want one call to /hello", calls, err)
	}
	go func() { _, _ = http.Get(s.HTTPBase + "/hello") }() //nolint:gosec,noctx
	if calls, err := s.WaitForCalls("hello", 2, 5*time.Second); err != nil || calls.Count < 2 {
		t.Fatalf("WaitForCalls(2) = %+v, %v", calls, err)
	}

	// A scenario from the generated config, and one created through the API.
	if err := s.ActivateScenario("from-config"); err != nil {
		t.Fatalf("ActivateScenario(from-config): %v", err)
	}
	if code, got := httpGet(t, s.HTTPBase+"/hello"); code != 201 || got != "configured" {
		t.Errorf("GET /hello with from-config active = %d %q, want 201 \"configured\"", code, got)
	}
	if err := s.DeactivateScenario("from-config"); err != nil {
		t.Fatalf("DeactivateScenario: %v", err)
	}
	if _, err := s.CreateScenario(Scenario{
		ID: "down", Name: "Down",
		Patches: []ScenarioPatch{{MockID: "hello", Status: status(503), Body: body("down")}},
	}); err != nil {
		t.Fatalf("CreateScenario: %v", err)
	}
	if err := s.ActivateScenario("down"); err != nil {
		t.Fatalf("ActivateScenario(down): %v", err)
	}
	if code, got := httpGet(t, s.HTTPBase+"/hello"); code != 503 || got != "down" {
		t.Errorf("GET /hello with down active = %d %q, want 503 \"down\"", code, got)
	}
	if active, err := s.ListActiveScenarios(); err != nil || len(active.Active) != 1 || active.Active[0] != "down" {
		t.Errorf("ListActiveScenarios = %+v, %v; want [down]", active, err)
	}
	if err := s.DeactivateScenario("down"); err != nil {
		t.Fatalf("DeactivateScenario: %v", err)
	}

	if err := s.SetFault(FaultConfig{Enabled: true, Status: status(502)}); err != nil {
		t.Fatalf("SetFault: %v", err)
	}
	if code, _ := httpGet(t, s.HTTPBase+"/hello"); code != 502 {
		t.Errorf("GET /hello with a fault = %d, want 502", code)
	}
	if err := s.ClearFault(); err != nil {
		t.Fatalf("ClearFault: %v", err)
	}
	if code, got := httpGet(t, s.HTTPBase+"/hello"); code != 200 || got != "hi" {
		t.Errorf("GET /hello after ClearFault = %d %q, want 200 \"hi\"", code, got)
	}

	if err := s.Reset(); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if mocks, err := s.ListMocks(); err != nil {
		t.Fatalf("ListMocks: %v", err)
	} else {
		for _, m := range mocks {
			if m.ID == "hello" {
				t.Errorf("mock hello survived Reset")
			}
		}
	}

	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := http.Get(s.APIBase + "/api/protocols"); err == nil { //nolint:gosec,noctx
		t.Error("the management API still answers after Stop")
	}
}
