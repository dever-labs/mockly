package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// scenarioAPI is a stand-in for the management API's scenario activation
// endpoint that records what it was asked.
type scenarioAPI struct {
	requests []string // "METHOD escaped-path?raw-query"
	packs    []string // the decoded ?pack= of each request
	status   int
	body     string
}

// startScenarioAPI serves api on a local port and points the CLI's config at
// it.
func startScenarioAPI(t *testing.T, api *scenarioAPI) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.requests = append(api.requests, r.Method+" "+r.URL.EscapedPath()+"?"+r.URL.RawQuery)
		api.packs = append(api.packs, r.URL.Query().Get("pack"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(api.status)
		_, _ = w.Write([]byte(api.body))
	}))
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "mockly.yaml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("mockly:\n  api:\n    port: %s\n", port)), 0o600); err != nil {
		t.Fatal(err)
	}
	old := cfgFile
	cfgFile = cfgPath
	t.Cleanup(func() { cfgFile = old })
}

func runScenario(args ...string) error {
	cmd := scenarioCmd()
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs(args)
	return cmd.Execute()
}

// --pack addresses a pack's scenario: it is sent as ?pack=, URL-escaped;
// without it the request is the one the CLI has always sent.
func TestScenarioActivatePassesThePack(t *testing.T) {
	api := &scenarioAPI{status: 200, body: `{}`}
	startScenarioAPI(t, api)

	const pack = "reg.example/acme/pay&x=1"
	for _, args := range [][]string{
		{"activate", "slow"},
		{"activate", "slow", "--pack", pack},
		{"deactivate", "slow"},
		{"deactivate", "slow", "--pack", pack},
	} {
		if err := runScenario(args...); err != nil {
			t.Fatalf("mockly scenario %v: %v", args, err)
		}
	}
	const q = "?pack=reg.example%2Facme%2Fpay%26x%3D1"
	want := []string{
		"POST /api/scenarios/slow/activate?",
		"POST /api/scenarios/slow/activate" + q,
		"DELETE /api/scenarios/slow/activate?",
		"DELETE /api/scenarios/slow/activate" + q,
	}
	if strings.Join(api.requests, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(api.requests, "\n"), strings.Join(want, "\n"))
	}
	if api.packs[1] != pack || api.packs[3] != pack || api.packs[0] != "" || api.packs[2] != "" {
		t.Fatalf("the API read ?pack= as %q", api.packs)
	}
}

// A scenario the API does not find is an error for both commands, with the
// API's message — which says when the id is a pack's and needs --pack.
func TestScenarioActivateReportsTheAPIError(t *testing.T) {
	api := &scenarioAPI{status: 404, body: `{"error":"scenario not found: no local scenario has the id \"down\", but pack reg.example/acme/pay has one"}`}
	startScenarioAPI(t, api)
	for _, verb := range []string{"activate", "deactivate"} {
		err := runScenario(verb, "down")
		if err == nil || !strings.Contains(err.Error(), `scenario "down" not found`) || !strings.Contains(err.Error(), "pack reg.example/acme/pay has one") {
			t.Fatalf("mockly scenario %s down: %v, want the API's not-found message", verb, err)
		}
	}
}
