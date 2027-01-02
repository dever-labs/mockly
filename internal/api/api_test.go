package api_test

import (
	"bytes"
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
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/mqttserver"
	"github.com/dever-labs/mockly/internal/protocols/natsserver"
	"github.com/dever-labs/mockly/internal/protocols/smtpserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
	"github.com/dever-labs/mockly/internal/streamregistry"
)

// stubStream is a minimal in-memory StreamProtocol implementation shared by
// stubHTTP/stubGRPC/stubGraphQL, so API-layer tests can exercise
// GET /api/streams, POST /api/streams/push, and POST /api/streams/close
// without a real protocol server.
type stubStream struct {
	infos  []streamregistry.Info
	pushes []struct{ connID, source, mockID, data string }
	closes []struct{ connID, source, mockID, errMsg string }
	err    error
}

func (s *stubStream) ListStreams() []streamregistry.Info { return s.infos }

func (s *stubStream) PushStream(connID, source, mockID, data string) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	s.pushes = append(s.pushes, struct{ connID, source, mockID, data string }{connID, source, mockID, data})
	return 1, nil
}

func (s *stubStream) CloseStream(connID, source, mockID, errMsg string) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	s.closes = append(s.closes, struct{ connID, source, mockID, errMsg string }{connID, source, mockID, errMsg})
	return 1, nil
}

// ---------------------------------------------------------------------------
// Stub protocol implementations
// ---------------------------------------------------------------------------

type stubHTTP struct {
	mocks      []config.HTTPMock
	callCounts map[string]int64
	stubStream
}

func (s *stubHTTP) StatusInfo() map[string]interface{} {
	return map[string]interface{}{"protocol": "http", "enabled": true}
}
func (s *stubHTTP) GetMocks() []config.HTTPMock  { return s.mocks }
func (s *stubHTTP) SetMocks(m []config.HTTPMock) { s.mocks = m; s.callCounts = nil }
func (s *stubHTTP) CallCount(mockID string) int64 {
	if s.callCounts == nil {
		return 0
	}
	return s.callCounts[mockID]
}
func (s *stubHTTP) CallCountOf(source, mockID string) int64 {
	if source == "" {
		return s.CallCount(mockID)
	}
	return s.callCounts[source+"\x00"+mockID]
}
func (s *stubHTTP) ResetCallCount(source, mockID string) {
	key := mockID
	if source != "" {
		key = source + "\x00" + mockID
	}
	delete(s.callCounts, key)
}
func (s *stubHTTP) ResetCallCounts() { s.callCounts = nil }

type stubWS struct {
	mocks []config.WebSocketMock
}

func (s *stubWS) StatusInfo() map[string]interface{} { return map[string]interface{}{"protocol": "ws"} }
func (s *stubWS) GetMocks() []config.WebSocketMock   { return s.mocks }
func (s *stubWS) SetMocks(m []config.WebSocketMock)  { s.mocks = m }

type stubGRPC struct {
	mocks []config.GRPCMock
	stubStream
}

func (s *stubGRPC) StatusInfo() map[string]interface{} {
	return map[string]interface{}{"protocol": "grpc"}
}
func (s *stubGRPC) GetMocks() []config.GRPCMock  { return s.mocks }
func (s *stubGRPC) SetMocks(m []config.GRPCMock) { s.mocks = m }

type stubGraphQL struct {
	mocks []config.GraphQLMock
	stubStream
}

func (s *stubGraphQL) StatusInfo() map[string]interface{} {
	return map[string]interface{}{"protocol": "graphql"}
}
func (s *stubGraphQL) GetMocks() []config.GraphQLMock  { return s.mocks }
func (s *stubGraphQL) SetMocks(m []config.GraphQLMock) { s.mocks = m }

type stubTCP struct {
	mocks []config.TCPMock
}

func (s *stubTCP) StatusInfo() map[string]interface{} {
	return map[string]interface{}{"protocol": "tcp"}
}
func (s *stubTCP) GetMocks() []config.TCPMock  { return s.mocks }
func (s *stubTCP) SetMocks(m []config.TCPMock) { s.mocks = m }

type stubRedis struct {
	mocks []config.RedisMock
}

func (s *stubRedis) StatusInfo() map[string]interface{} {
	return map[string]interface{}{"protocol": "redis"}
}
func (s *stubRedis) GetMocks() []config.RedisMock  { return s.mocks }
func (s *stubRedis) SetMocks(m []config.RedisMock) { s.mocks = m }
func (s *stubRedis) ResetData()                    {}

type stubSMTP struct {
	inbox *smtpserver.Inbox
	rules []config.SMTPRule
}

func (s *stubSMTP) StatusInfo() map[string]interface{} {
	return map[string]interface{}{"protocol": "smtp"}
}
func (s *stubSMTP) GetRules() []config.SMTPRule  { return s.rules }
func (s *stubSMTP) SetRules(r []config.SMTPRule) { s.rules = r }
func (s *stubSMTP) GetInbox() *smtpserver.Inbox  { return s.inbox }

type stubMQTT struct {
	ms    *mqttserver.MessageStore
	mocks []config.MQTTMock
}

func (s *stubMQTT) StatusInfo() map[string]interface{} {
	return map[string]interface{}{"protocol": "mqtt"}
}
func (s *stubMQTT) GetMocks() []config.MQTTMock               { return s.mocks }
func (s *stubMQTT) SetMocks(m []config.MQTTMock)              { s.mocks = m }
func (s *stubMQTT) GetMessageStore() *mqttserver.MessageStore { return s.ms }

type stubNATS struct {
	ms    *natsserver.MessageStore
	mocks []config.NATSMock
}

func (s *stubNATS) StatusInfo() map[string]interface{} {
	return map[string]interface{}{"protocol": "nats"}
}
func (s *stubNATS) GetMocks() []config.NATSMock               { return s.mocks }
func (s *stubNATS) SetMocks(m []config.NATSMock)              { s.mocks = m }
func (s *stubNATS) GetMessageStore() *natsserver.MessageStore { return s.ms }

type stubSNMP struct {
	mocks    []config.SNMPMock
	traps    []config.SNMPTrap
	lastSent string
}

func (s *stubSNMP) StatusInfo() map[string]interface{} {
	return map[string]interface{}{"protocol": "snmp"}
}
func (s *stubSNMP) GetMocks() []config.SNMPMock  { return s.mocks }
func (s *stubSNMP) SetMocks(m []config.SNMPMock) { s.mocks = m }
func (s *stubSNMP) GetTraps() []config.SNMPTrap  { return s.traps }
func (s *stubSNMP) SetTraps(t []config.SNMPTrap) { s.traps = t }
func (s *stubSNMP) SendTrap(id string) error {
	for _, t := range s.traps {
		if t.ID == id {
			s.lastSent = id
			return nil
		}
	}
	return fmt.Errorf("trap %q not found", id)
}

// ---------------------------------------------------------------------------
// Helper: start an API server on a free port
// ---------------------------------------------------------------------------

func startAPIWithLogger(t *testing.T) (string, *stubHTTP, *stubGraphQL, *scenarios.Store, *stubSNMP, *logger.Logger) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	cfg := &config.Config{}
	cfg.Mockly.API.Port = port

	sc := scenarios.New(nil)
	store := state.New()
	log := logger.New(100)

	httpStub := &stubHTTP{}
	graphqlStub := &stubGraphQL{}
	smtpStub := &stubSMTP{inbox: smtpserver.NewInbox(50)}
	mqttStub := &stubMQTT{ms: mqttserver.NewMessageStore(50)}
	natsStub := &stubNATS{ms: natsserver.NewMessageStore(50)}
	snmpStub := &stubSNMP{}

	srv := api.New(
		cfg, store, sc, log, nil,
		httpStub,
		&stubWS{},
		&stubGRPC{},
		graphqlStub,
		&stubTCP{},
		&stubRedis{},
		smtpStub,
		mqttStub,
		natsStub,
		snmpStub,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
	)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitForHTTP(t, base+"/api/protocols", 2*time.Second)
	return base, httpStub, graphqlStub, sc, snmpStub, log
}

func startAPI(t *testing.T) (string, *stubHTTP, *stubGraphQL, *scenarios.Store, *stubSNMP) {
	t.Helper()
	base, httpStub, graphqlStub, sc, snmpStub, _ := startAPIWithLogger(t)
	return base, httpStub, graphqlStub, sc, snmpStub
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestAPI_GetProtocols(t *testing.T) {
	base, _, _, _, _ := startAPI(t)

	resp, err := http.Get(base + "/api/protocols")
	if err != nil {
		t.Fatalf("GET /api/protocols: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode != 200 {
		t.Errorf("want 200, got %d", resp.StatusCode)
	}
	var body []map[string]interface{}
	mustDecodeJSON(t, resp.Body, &body)
	if len(body) == 0 {
		t.Error("expected at least one protocol in the list")
	}
}

func TestAPI_HTTP_CRUD(t *testing.T) {
	base, httpStub, _, _, _ := startAPI(t)

	// Create a mock.
	mock := map[string]interface{}{
		"id":       "test-mock",
		"request":  map[string]interface{}{"method": "GET", "path": "/test"},
		"response": map[string]interface{}{"status": 200, "body": `{"ok":true}`},
	}
	postBody, _ := json.Marshal(mock)
	resp, err := http.Post(base+"/api/mocks/http", "application/json", bytes.NewReader(postBody))
	if err != nil {
		t.Fatalf("POST /api/mocks/http: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Errorf("create: want 201, got %d", resp.StatusCode)
	}
	if len(httpStub.GetMocks()) != 1 {
		t.Fatalf("expected 1 mock after create, got %d", len(httpStub.GetMocks()))
	}

	// List mocks.
	resp2, err := http.Get(base + "/api/mocks/http")
	if err != nil {
		t.Fatalf("GET /api/mocks/http: %v", err)
	}
	defer resp2.Body.Close() //nolint:errcheck
	if resp2.StatusCode != 200 {
		t.Errorf("list: want 200, got %d", resp2.StatusCode)
	}
	var mocks []config.HTTPMock
	mustDecodeJSON(t, resp2.Body, &mocks)
	if len(mocks) != 1 || mocks[0].ID != "test-mock" {
		t.Errorf("unexpected mocks list: %+v", mocks)
	}

	// Update mock.
	updated := mock
	updated["response"] = map[string]interface{}{"status": 404, "body": "not found"}
	putBody, _ := json.Marshal(updated)
	req, _ := http.NewRequest(http.MethodPut, base+"/api/mocks/http/test-mock", bytes.NewReader(putBody))
	req.Header.Set("Content-Type", "application/json")
	resp3, _ := http.DefaultClient.Do(req)
	_ = resp3.Body.Close()
	if resp3.StatusCode != 200 {
		t.Errorf("update: want 200, got %d", resp3.StatusCode)
	}

	// Delete mock.
	req4, _ := http.NewRequest(http.MethodDelete, base+"/api/mocks/http/test-mock", nil)
	resp4, _ := http.DefaultClient.Do(req4)
	_ = resp4.Body.Close()
	if resp4.StatusCode != 200 {
		t.Errorf("delete: want 200, got %d", resp4.StatusCode)
	}
	if len(httpStub.GetMocks()) != 0 {
		t.Errorf("expected 0 mocks after delete, got %d", len(httpStub.GetMocks()))
	}
}

// TestAPI_HTTP_AddUpsertsByID verifies that POSTing a mock whose ID already
// exists replaces it in place instead of appending a duplicate — important
// for "mockly add page --file/--dir", whose generated mock IDs are
// deterministic, so re-running the same scaffold command (e.g. after
// editing the page's content) must be idempotent, not additive.
func TestAPI_HTTP_AddUpsertsByID(t *testing.T) {
	base, httpStub, _, _, _ := startAPI(t)

	mock := map[string]interface{}{
		"id":       "dup-mock",
		"request":  map[string]interface{}{"method": "GET", "path": "/dup"},
		"response": map[string]interface{}{"status": 200, "body": "first"},
	}
	postBody, _ := json.Marshal(mock)
	resp, err := http.Post(base+"/api/mocks/http", "application/json", bytes.NewReader(postBody))
	if err != nil {
		t.Fatalf("POST #1: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Fatalf("POST #1: want 201, got %d", resp.StatusCode)
	}

	mock["response"] = map[string]interface{}{"status": 200, "body": "second"}
	postBody2, _ := json.Marshal(mock)
	resp2, err := http.Post(base+"/api/mocks/http", "application/json", bytes.NewReader(postBody2))
	if err != nil {
		t.Fatalf("POST #2: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != 201 {
		t.Fatalf("POST #2: want 201, got %d", resp2.StatusCode)
	}

	mocks := httpStub.GetMocks()
	if len(mocks) != 1 {
		t.Fatalf("expected 1 mock after re-POSTing same ID, got %d", len(mocks))
	}
	if mocks[0].Response.Body.Literal != "second" {
		t.Errorf("expected upserted mock's body = %q, got %q", "second", mocks[0].Response.Body.Literal)
	}
}

// TestAPI_HTTP_AddRejectsBodyDir verifies that POSTing a mock with
// body.dir set is rejected by the single-mock add endpoint (it has no way
// to expand a directory into several mocks) and points the caller at the
// right command instead.
func TestAPI_HTTP_AddRejectsBodyDir(t *testing.T) {
	base, _, _, _, _ := startAPI(t)

	mock := map[string]interface{}{
		"id":       "dir-mock",
		"request":  map[string]interface{}{"method": "GET", "path": "/site"},
		"response": map[string]interface{}{"status": 200, "body": map[string]string{"dir": "./site"}},
	}
	postBody, _ := json.Marshal(mock)
	resp, err := http.Post(base+"/api/mocks/http", "application/json", bytes.NewReader(postBody))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != 400 {
		t.Fatalf("want 400 for body.dir via single-mock endpoint, got %d", resp.StatusCode)
	}
}

// TestAPI_HTTP_AddRejectsBodyFile verifies that the single-mock add
// endpoint rejects a body.file reference outright, rather than resolving
// it against the server's own filesystem — the management API is a
// network-reachable control plane and must never resolve a caller-
// supplied path, even a relative one validated against escapes (CWE-22).
// Only mockly.yaml (config.Load, in-process, trusted) may reference files
// by path; "mockly add page --file" instead reads the file client-side
// and sends its content as a literal body (see cmd/mockly/mocks.go).
func TestAPI_HTTP_AddRejectsBodyFile(t *testing.T) {
	base, httpStub, _, _, _ := startAPI(t)

	mock := map[string]interface{}{
		"id":       "file-mock",
		"request":  map[string]interface{}{"method": "GET", "path": "/page"},
		"response": map[string]interface{}{"status": 200, "body": map[string]string{"file": "page.html"}},
	}
	postBody, _ := json.Marshal(mock)
	resp, err := http.Post(base+"/api/mocks/http", "application/json", bytes.NewReader(postBody))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != 400 {
		t.Fatalf("want 400 for body.file via single-mock endpoint, got %d", resp.StatusCode)
	}
	if len(httpStub.GetMocks()) != 0 {
		t.Errorf("expected no mock to be added, got %d", len(httpStub.GetMocks()))
	}
}

func TestAPI_Scenarios_CRUD(t *testing.T) {
	base, _, _, sc, _ := startAPI(t)

	// Create scenario.
	payload := map[string]interface{}{
		"id":   "s1",
		"name": "Test Scenario",
		"patches": []map[string]interface{}{
			{"mock_id": "m1", "status": 503},
		},
	}
	body, _ := json.Marshal(payload)
	resp, err := http.Post(base+"/api/scenarios", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /api/scenarios: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Errorf("create scenario: want 201, got %d", resp.StatusCode)
	}

	// Activate scenario.
	resp2, _ := http.Post(base+"/api/scenarios/s1/activate", "application/json", nil)
	_ = resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Errorf("activate: want 200, got %d", resp2.StatusCode)
	}
	if !isActive(sc, "s1") {
		t.Error("scenario s1 should be active")
	}

	// Deactivate scenario — uses DELETE /api/scenarios/{id}/activate
	req3, _ := http.NewRequest(http.MethodDelete, base+"/api/scenarios/s1/activate", nil)
	resp3, _ := http.DefaultClient.Do(req3)
	_ = resp3.Body.Close()
	if resp3.StatusCode != 200 {
		t.Errorf("deactivate: want 200, got %d", resp3.StatusCode)
	}
	if isActive(sc, "s1") {
		t.Error("scenario s1 should be inactive after deactivate")
	}
}

func TestAPI_Fault_SetClear(t *testing.T) {
	base, _, _, sc, _ := startAPI(t)

	// Set HTTP fault.
	fault := map[string]interface{}{
		"status":     503,
		"error_rate": 1.0,
	}
	body, _ := json.Marshal(fault)
	resp, _ := http.Post(base+"/api/fault/http", "application/json", bytes.NewReader(body))
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("set fault: want 200, got %d", resp.StatusCode)
	}
	if f := sc.DirectFaults().HTTP; f == nil || f.Status != 503 {
		t.Errorf("fault not set correctly: %+v", f)
	}

	// Clear fault.
	req, _ := http.NewRequest(http.MethodDelete, base+"/api/fault", nil)
	resp2, _ := http.DefaultClient.Do(req)
	_ = resp2.Body.Close()
	if resp2.StatusCode != 204 {
		t.Errorf("clear fault: want 204, got %d", resp2.StatusCode)
	}
	if sc.DirectFaults().HTTP != nil {
		t.Error("fault should be nil after clear")
	}
}

func TestAPI_Reset(t *testing.T) {
	// See TestAPI_Reset_RealServer for sequences and seq counters, which
	// need a real HTTP mock server.
	base, httpStub, _, sc, _, log := startAPIWithLogger(t)

	// Set some state.
	sc.SetDirectFaults(config.ProtocolFaults{HTTP: &config.HTTPFault{Status: 500}})
	log.Log(logger.Entry{ID: "before-reset", Protocol: "http"})
	httpStub.SetMocks([]config.HTTPMock{{ID: "added-at-runtime"}})
	httpStub.callCounts = map[string]int64{"added-at-runtime": 3}
	if r, err := http.Post(base+"/api/state", "application/json", strings.NewReader(`{"k":"v"}`)); err != nil {
		t.Fatal(err)
	} else {
		_ = r.Body.Close()
	}

	// Reset.
	resp, _ := http.Post(base+"/api/reset", "application/json", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("reset: want 200, got %d", resp.StatusCode)
	}
	if sc.DirectFaults().HTTP != nil {
		t.Error("fault should be cleared after reset")
	}
	if n := len(log.Entries()); n != 0 {
		t.Errorf("%d log entries after reset, want 0", n)
	}
	if len(httpStub.mocks) != 0 || httpStub.CallCount("added-at-runtime") != 0 {
		t.Errorf("HTTP mocks after reset: %v (calls %d), want the config's (none)", httpStub.mocks, httpStub.CallCount("added-at-runtime"))
	}
	resp2, err := http.Get(base + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close() //nolint:errcheck
	var st map[string]string
	mustDecodeJSON(t, resp2.Body, &st)
	if len(st) != 0 {
		t.Errorf("state after reset: %v, want empty", st)
	}
}

func TestAPI_State_SetGet(t *testing.T) {
	base, _, _, _, _ := startAPI(t)

	// Set state key.
	body := `{"my-key":"test-val"}`
	resp, _ := http.Post(base+"/api/state", "application/json", strings.NewReader(body))
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("set state: want 200, got %d", resp.StatusCode)
	}

	// Get all state keys.
	resp2, err := http.Get(base + "/api/state")
	if err != nil {
		t.Fatalf("GET /api/state: %v", err)
	}
	defer resp2.Body.Close() //nolint:errcheck
	if resp2.StatusCode != 200 {
		t.Errorf("get state: want 200, got %d", resp2.StatusCode)
	}
	var result map[string]string
	mustDecodeJSON(t, resp2.Body, &result)
	if result["my-key"] != "test-val" {
		t.Errorf("want test-val, got %q", result["my-key"])
	}
}

func TestAPI_Logs(t *testing.T) {
	base, _, _, _, _ := startAPI(t)

	resp, err := http.Get(base + "/api/logs")
	if err != nil {
		t.Fatalf("GET /api/logs: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != 200 {
		t.Errorf("GET /api/logs: want 200, got %d", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// isActive checks if a scenario ID is in the active set.
func isActive(sc *scenarios.Store, id string) bool {
	for _, a := range sc.ActiveIDs() {
		if a == id {
			return true
		}
	}
	return false
}

func mustDecodeJSON(t *testing.T, r io.Reader, v interface{}) {
	t.Helper()
	if err := json.NewDecoder(r).Decode(v); err != nil {
		t.Fatalf("JSON decode error: %v", err)
	}
}

func waitForHTTP(t *testing.T, url string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("server did not become ready at %s within %v", url, timeout)
}

// ---------------------------------------------------------------------------
// SNMP API handler tests
// ---------------------------------------------------------------------------

func TestAPI_SNMP_MockCRUD(t *testing.T) {
	base, _, _, _, snmpStub := startAPI(t)

	// List — initially empty.
	resp, err := http.Get(base + "/api/mocks/snmp")
	if err != nil {
		t.Fatalf("GET /api/mocks/snmp: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != 200 {
		t.Fatalf("list: want 200, got %d", resp.StatusCode)
	}
	var initial []config.SNMPMock
	mustDecodeJSON(t, resp.Body, &initial)
	if len(initial) != 0 {
		t.Fatalf("expected empty list, got %d", len(initial))
	}

	// Create.
	mock := map[string]interface{}{
		"id":    "sys-descr",
		"oid":   "1.3.6.1.2.1.1.1.0",
		"type":  "string",
		"value": "Test Device",
	}
	body, _ := json.Marshal(mock)
	resp2, err := http.Post(base+"/api/mocks/snmp", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /api/mocks/snmp: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != 201 {
		t.Errorf("create: want 201, got %d", resp2.StatusCode)
	}
	if len(snmpStub.GetMocks()) != 1 || snmpStub.GetMocks()[0].ID != "sys-descr" {
		t.Fatalf("stub not updated after create: %+v", snmpStub.GetMocks())
	}

	// List — one mock now.
	resp3, err := http.Get(base + "/api/mocks/snmp")
	if err != nil {
		t.Fatalf("list snmp mocks: %v", err)
	}
	defer resp3.Body.Close() //nolint:errcheck
	var listed []config.SNMPMock
	mustDecodeJSON(t, resp3.Body, &listed)
	if len(listed) != 1 || listed[0].OID != "1.3.6.1.2.1.1.1.0" {
		t.Errorf("list after create: unexpected %+v", listed)
	}

	// Update.
	updated := map[string]interface{}{
		"id":    "sys-descr",
		"oid":   "1.3.6.1.2.1.1.1.0",
		"type":  "string",
		"value": "Updated Device",
	}
	putBody, _ := json.Marshal(updated)
	req, _ := http.NewRequest(http.MethodPut, base+"/api/mocks/snmp/sys-descr", bytes.NewReader(putBody))
	req.Header.Set("Content-Type", "application/json")
	resp4, _ := http.DefaultClient.Do(req)
	_ = resp4.Body.Close()
	if resp4.StatusCode != 200 {
		t.Errorf("update: want 200, got %d", resp4.StatusCode)
	}
	if snmpStub.GetMocks()[0].Value != "Updated Device" {
		t.Errorf("update not reflected in stub: %+v", snmpStub.GetMocks())
	}

	// Delete.
	req5, _ := http.NewRequest(http.MethodDelete, base+"/api/mocks/snmp/sys-descr", nil)
	resp5, _ := http.DefaultClient.Do(req5)
	_ = resp5.Body.Close()
	if resp5.StatusCode != 200 {
		t.Errorf("delete: want 200, got %d", resp5.StatusCode)
	}
	if len(snmpStub.GetMocks()) != 0 {
		t.Errorf("expected 0 mocks after delete, got %d", len(snmpStub.GetMocks()))
	}
}

func TestAPI_SNMP_TrapsCRUD(t *testing.T) {
	base, _, _, _, snmpStub := startAPI(t)

	// List — initially empty.
	resp, err := http.Get(base + "/api/snmp/traps")
	if err != nil {
		t.Fatalf("GET /api/snmp/traps: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != 200 {
		t.Fatalf("list: want 200, got %d", resp.StatusCode)
	}
	var initial []config.SNMPTrap
	mustDecodeJSON(t, resp.Body, &initial)
	if len(initial) != 0 {
		t.Fatalf("expected empty list, got %d", len(initial))
	}

	// Add trap.
	trap := map[string]interface{}{
		"id":        "cold-start",
		"target":    "127.0.0.1:1162",
		"version":   "2c",
		"community": "public",
		"oid":       "1.3.6.1.6.3.1.1.5.1",
	}
	body, _ := json.Marshal(trap)
	resp2, err := http.Post(base+"/api/snmp/traps", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /api/snmp/traps: %v", err)
	}
	defer resp2.Body.Close() //nolint:errcheck
	if resp2.StatusCode != 201 {
		b, _ := io.ReadAll(resp2.Body)
		t.Fatalf("create trap: want 201, got %d — %s", resp2.StatusCode, b)
	}
	if len(snmpStub.GetTraps()) != 1 || snmpStub.GetTraps()[0].ID != "cold-start" {
		t.Fatalf("stub not updated after add trap: %+v", snmpStub.GetTraps())
	}

	// List — one trap now.
	resp3, err := http.Get(base + "/api/snmp/traps")
	if err != nil {
		t.Fatalf("list snmp traps: %v", err)
	}
	defer resp3.Body.Close() //nolint:errcheck
	var listed []config.SNMPTrap
	mustDecodeJSON(t, resp3.Body, &listed)
	if len(listed) != 1 || listed[0].Target != "127.0.0.1:1162" {
		t.Errorf("list traps after add: unexpected %+v", listed)
	}
}

func TestAPI_SNMP_SendTrap(t *testing.T) {
	base, _, _, _, snmpStub := startAPI(t)

	// Seed a trap directly in the stub so we can send it.
	snmpStub.SetTraps([]config.SNMPTrap{
		{ID: "test-trap", Target: "127.0.0.1:1162", OID: "1.3.6.1.6.3.1.1.5.1"},
	})

	resp, err := http.Post(base+"/api/snmp/traps/test-trap/send", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /api/snmp/traps/test-trap/send: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("send trap: want 200, got %d — %s", resp.StatusCode, b)
	}
	if snmpStub.lastSent != "test-trap" {
		t.Errorf("SendTrap not called with expected id: got %q", snmpStub.lastSent)
	}
}

func TestAPI_SNMP_SendTrap_NotFound(t *testing.T) {
	base, _, _, _, _ := startAPI(t)

	resp, err := http.Post(base+"/api/snmp/traps/nonexistent/send", "application/json", nil)
	if err != nil {
		t.Fatalf("POST send nonexistent trap: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != 500 {
		t.Errorf("nonexistent trap: want 500, got %d", resp.StatusCode)
	}
}

func TestAPI_SNMP_UpdateMock_NotFound(t *testing.T) {
	base, _, _, _, _ := startAPI(t)

	body, _ := json.Marshal(map[string]interface{}{
		"id": "ghost", "oid": "1.2.3", "type": "string", "value": "x",
	})
	req, _ := http.NewRequest(http.MethodPut, base+"/api/mocks/snmp/ghost", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, _ := http.DefaultClient.Do(req)
	_ = resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("update missing mock: want 404, got %d", resp.StatusCode)
	}
}
