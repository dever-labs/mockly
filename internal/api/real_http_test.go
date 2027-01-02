package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/api"
	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/httpserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// realHTTPAPI is the management API driving a real HTTP mock server, as
// `mockly start` wires them.
type realHTTPAPI struct {
	api, mock string // base URLs
	store     *state.Store
	sc        *scenarios.Store
	log       *logger.Logger
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close() //nolint:errcheck
	return ln.Addr().(*net.TCPAddr).Port
}

func startRealHTTPAPI(t *testing.T, mocks []config.HTTPMock, scs []config.Scenario) realHTTPAPI {
	t.Helper()
	engine.ResetSequences() // the counters are process-wide
	cfg := &config.Config{}
	cfg.Mockly.API.Port = freeTCPPort(t)
	cfg.Protocols.HTTP = &config.HTTPConfig{Enabled: true, Port: freeTCPPort(t), Mocks: mocks}
	cfg.Scenarios = scs

	store, sc, log := state.New(), scenarios.New(scs), logger.New(100)
	httpSrv := httpserver.New(cfg.Protocols.HTTP, store, sc, log, nil)
	apiSrv := api.New(cfg, store, sc, log, nil, httpSrv,
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go httpSrv.Start(ctx) //nolint:errcheck
	go apiSrv.Start(ctx)  //nolint:errcheck

	a := realHTTPAPI{
		api:   fmt.Sprintf("http://127.0.0.1:%d", cfg.Mockly.API.Port),
		mock:  fmt.Sprintf("http://127.0.0.1:%d", cfg.Protocols.HTTP.Port),
		store: store, sc: sc, log: log,
	}
	waitForHTTP(t, a.api+"/api/health", 2*time.Second)
	waitForHTTP(t, a.mock+"/", 2*time.Second)
	return a
}

// get returns the status and body of GET url.
func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

// wantBodies checks successive GETs of url answer the bodies given.
func wantBodies(t *testing.T, url string, want ...string) {
	t.Helper()
	for i, w := range want {
		if _, got := get(t, url); got != w {
			t.Errorf("GET %s #%d: body %q, want %q", url, i+1, got, w)
		}
	}
}

func seqMock(id, path string, bodies ...string) config.HTTPMock {
	m := config.HTTPMock{ID: id, Request: config.HTTPRequest{Method: "GET", Path: path}}
	for _, b := range bodies {
		m.Sequence = append(m.Sequence, config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(b)})
	}
	return m
}

type callsBody struct {
	Count int64          `json:"count"`
	Calls []logger.Entry `json:"calls"`
}

func getCalls(t *testing.T, base, mockID string) callsBody {
	t.Helper()
	status, body := get(t, base+"/api/calls/http/"+mockID)
	if status != 200 {
		t.Fatalf("GET /api/calls/http/%s: %d %s", mockID, status, body)
	}
	var c callsBody
	if err := json.Unmarshal([]byte(body), &c); err != nil {
		t.Fatalf("decoding %q: %v", body, err)
	}
	return c
}

func send(t *testing.T, method, url, body string) int {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// Clearing one mock's calls resets its count, so its sequence starts over,
// and leaves every other mock's alone.
func TestAPI_ClearHTTPMockCalls_RealServer(t *testing.T) {
	a := startRealHTTPAPI(t, []config.HTTPMock{
		seqMock("a", "/a", "a1", "a2", "a3"),
		seqMock("b", "/b", "b1", "b2", "b3"),
	}, nil)

	wantBodies(t, a.mock+"/a", "a1", "a2")
	wantBodies(t, a.mock+"/b", "b1")
	if c := getCalls(t, a.api, "a"); c.Count != 2 || len(c.Calls) != 2 {
		t.Fatalf("a before clearing: count %d, %d calls; want 2, 2", c.Count, len(c.Calls))
	}

	if status := send(t, "DELETE", a.api+"/api/calls/http/a", ""); status != 200 {
		t.Fatalf("DELETE /api/calls/http/a: %d", status)
	}
	if c := getCalls(t, a.api, "a"); c.Count != 0 || len(c.Calls) != 0 {
		t.Errorf("a after clearing: count %d, %d calls; want 0, 0", c.Count, len(c.Calls))
	}
	if c := getCalls(t, a.api, "b"); c.Count != 1 || len(c.Calls) != 1 {
		t.Errorf("b after clearing a: count %d, %d calls; want 1, 1", c.Count, len(c.Calls))
	}
	wantBodies(t, a.mock+"/a", "a1") // restarted
	wantBodies(t, a.mock+"/b", "b2") // carried on

	// Clearing all calls restarts every sequence.
	if status := send(t, "DELETE", a.api+"/api/calls/http", ""); status != 200 {
		t.Fatalf("DELETE /api/calls/http: %d", status)
	}
	if c := getCalls(t, a.api, "b"); c.Count != 0 || len(c.Calls) != 0 {
		t.Errorf("b after clearing all: count %d, %d calls; want 0, 0", c.Count, len(c.Calls))
	}
	wantBodies(t, a.mock+"/a", "a1")
	wantBodies(t, a.mock+"/b", "b1")
}

// POST /api/reset puts a running instance back to how it started: mock
// sequences and seq counters restart, and logs, state, faults, active
// scenarios and API-made mock changes are gone.
func TestAPI_Reset_RealServer(t *testing.T) {
	counter := config.HTTPMock{ID: "counter", Request: config.HTTPRequest{Method: "GET", Path: "/counter"},
		Response: config.HTTPResponse{Status: 200, Body: config.NewHTTPBodyLiteral(`{{seq "api-reset-test"}}`)}}
	a := startRealHTTPAPI(t, []config.HTTPMock{seqMock("seq", "/seq", "s1", "s2"), counter},
		[]config.Scenario{{ID: "down", Patches: []config.MockPatch{{MockID: "counter", Status: 503}}}})

	wantBodies(t, a.mock+"/seq", "s1", "s2")
	wantBodies(t, a.mock+"/counter", "1", "2")
	a.store.Set("k", "v")
	if status := send(t, "POST", a.api+"/api/fault/http", `{"status": 500}`); status != 200 {
		t.Fatalf("POST /api/fault/http: %d", status)
	}
	if status := send(t, "POST", a.api+"/api/scenarios/down/activate", ""); status != 200 {
		t.Fatalf("activate: %d", status)
	}
	if status := send(t, "POST", a.api+"/api/mocks/http", `{"id":"added","request":{"method":"GET","path":"/added"},"response":{"status":200}}`); status != 201 {
		t.Fatalf("add mock: %d", status)
	}
	if status := send(t, "DELETE", a.api+"/api/mocks/http/seq", ""); status != 200 && status != 204 {
		t.Fatalf("delete mock: %d", status)
	}

	if status := send(t, "POST", a.api+"/api/reset", ""); status != 200 {
		t.Fatalf("POST /api/reset: %d", status)
	}

	if n := len(a.log.Entries()); n != 0 {
		t.Errorf("%d log entries after reset, want 0", n)
	}
	if all := a.store.All(); len(all) != 0 {
		t.Errorf("state after reset: %v, want empty", all)
	}
	if f := a.sc.DirectFaults(); f.HTTP != nil {
		t.Errorf("HTTP fault after reset: %+v", f.HTTP)
	}
	if ids := a.sc.ActiveIDs(); len(ids) != 0 {
		t.Errorf("active scenarios after reset: %v", ids)
	}
	_, body := get(t, a.api+"/api/mocks/http")
	var mocks []config.HTTPMock
	if err := json.Unmarshal([]byte(body), &mocks); err != nil {
		t.Fatalf("decoding mocks %q: %v", body, err)
	}
	var ids []string
	for _, m := range mocks {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "seq,counter" {
		t.Errorf("mocks after reset: %v, want the config's [seq counter]", ids)
	}

	// No fault or scenario answers, and the counters start over.
	wantBodies(t, a.mock+"/seq", "s1")
	wantBodies(t, a.mock+"/counter", "1")
	if status, _ := get(t, a.mock+"/added"); status != http.StatusNotFound {
		t.Errorf("GET /added after reset: %d, want 404", status)
	}
}
