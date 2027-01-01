package graphqlserver

// End-to-end tests: a real HTTP / WebSocket client talking to a started
// server, covering raw application/graphql bodies, scenario patches and
// protocol faults.

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// startHTTPTestServer starts a real GraphQL server on a free port and returns
// it with its endpoint URL.
func startHTTPTestServer(t *testing.T, mocks []config.GraphQLMock) (*Server, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	srv := New(&config.GraphQLConfig{Enabled: true, Port: port, Path: "/graphql"}, state.New(), scenarios.New(nil), logger.New(10))
	srv.SetMocks(mocks)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck

	endpoint := "http://" + net.JoinHostPort("127.0.0.1", itoa(port)) + "/graphql"
	waitForHTTP(t, endpoint, 2*time.Second)
	return srv, endpoint
}

func post(t *testing.T, endpoint, contentType, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(endpoint, contentType, strings.NewReader(body)) //nolint:gosec,noctx
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func postJSONQuery(t *testing.T, endpoint, query, opName string) (int, string) {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"query": query, "operationName": opName})
	return post(t, endpoint, "application/json", string(b))
}

func activateScenario(t *testing.T, srv *Server, sc config.Scenario) {
	t.Helper()
	srv.scenarios.Set(sc)
	if !srv.scenarios.Activate(sc.ID) {
		t.Fatalf("activate scenario %q failed", sc.ID)
	}
}

var getUserMock = config.GraphQLMock{
	ID: "get-user", OperationType: "query", OperationName: "GetUser",
	Response: map[string]interface{}{"user": map[string]interface{}{"name": "alice"}},
}

func TestE2E_RawGraphQLBody(t *testing.T) {
	_, endpoint := startHTTPTestServer(t, []config.GraphQLMock{
		getUserMock,
		{ID: "any-mutation", OperationType: "mutation", Response: map[string]interface{}{"ok": true}},
	})

	t.Run("operationName from query string", func(t *testing.T) {
		u := endpoint + "?operationName=GetUser&variables=" + url.QueryEscape(`{"id":1}`)
		code, body := post(t, u, "application/graphql; charset=utf-8", "query GetUser { user { name } }")
		if code != http.StatusOK || !strings.Contains(body, `"alice"`) {
			t.Fatalf("got %d %s, want 200 with alice", code, body)
		}
	})

	t.Run("operation type from raw document", func(t *testing.T) {
		code, body := post(t, endpoint, "application/graphql", "mutation { doIt }")
		if code != http.StatusOK || !strings.Contains(body, `"ok":true`) {
			t.Fatalf("got %d %s, want 200 with ok:true", code, body)
		}
	})

	t.Run("charset parameter on the content type", func(t *testing.T) {
		code, body := post(t, endpoint+"?operationName=GetUser", "application/graphql; charset=utf-8", "query GetUser { user { name } }")
		if code != http.StatusOK || !strings.Contains(body, `"alice"`) {
			t.Fatalf("got %d %s, want 200 with alice", code, body)
		}
	})

	t.Run("empty body takes the query from the URL", func(t *testing.T) {
		u := endpoint + "?operationName=GetUser&query=" + url.QueryEscape("query GetUser { user { name } }")
		code, body := post(t, u, "application/graphql", "")
		if code != http.StatusOK || !strings.Contains(body, `"alice"`) {
			t.Fatalf("got %d %s, want 200 with alice", code, body)
		}
	})

	t.Run("unparseable variables are ignored", func(t *testing.T) {
		code, body := post(t, endpoint+"?variables=notjson", "application/graphql", "mutation { doIt }")
		if code != http.StatusOK || !strings.Contains(body, `"ok":true`) {
			t.Fatalf("got %d %s, want 200 with ok:true", code, body)
		}
	})
}

// TestE2E_GETWithNonObjectVariables pins that a GET whose variables are not a
// JSON object (variables are never used for matching) is still served.
func TestE2E_GETWithNonObjectVariables(t *testing.T) {
	_, endpoint := startHTTPTestServer(t, []config.GraphQLMock{getUserMock})
	u := endpoint + "?operationName=GetUser&variables=%5B%5D&query=" + url.QueryEscape("query GetUser { user { name } }")
	resp, err := http.Get(u) //nolint:gosec,noctx
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), `"alice"`) {
		t.Fatalf("got %d %s, want 200 with alice", resp.StatusCode, b)
	}
}

func TestE2E_ScenarioPatches(t *testing.T) {
	const query = "query GetUser { user { name } }"

	t.Run("disabled", func(t *testing.T) {
		srv, endpoint := startHTTPTestServer(t, []config.GraphQLMock{getUserMock})
		activateScenario(t, srv, config.Scenario{ID: "s", Patches: []config.MockPatch{{MockID: "get-user", Disabled: true}}})
		code, body := postJSONQuery(t, endpoint, query, "GetUser")
		if code != http.StatusOK || !strings.Contains(body, "mock disabled by active scenario") || strings.Contains(body, "alice") {
			t.Fatalf("got %d %s, want disabled error", code, body)
		}
	})

	t.Run("body and delay", func(t *testing.T) {
		srv, endpoint := startHTTPTestServer(t, []config.GraphQLMock{getUserMock})
		activateScenario(t, srv, config.Scenario{ID: "s", Patches: []config.MockPatch{{
			MockID: "get-user", Body: `{"data":{"user":{"name":"bob"}}}`, Delay: &config.Duration{Duration: 150 * time.Millisecond},
		}}})
		start := time.Now()
		code, body := postJSONQuery(t, endpoint, query, "GetUser")
		if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
			t.Errorf("elapsed %v, want >= 150ms patch delay", elapsed)
		}
		if code != http.StatusOK || body != `{"data":{"user":{"name":"bob"}}}` {
			t.Fatalf("got %d %s, want patched body", code, body)
		}
	})

	t.Run("status", func(t *testing.T) {
		srv, endpoint := startHTTPTestServer(t, []config.GraphQLMock{getUserMock})
		activateScenario(t, srv, config.Scenario{ID: "s", Patches: []config.MockPatch{{MockID: "get-user", Status: http.StatusTeapot}}})
		code, body := postJSONQuery(t, endpoint, query, "GetUser")
		if code != http.StatusTeapot || !strings.Contains(body, "alice") {
			t.Fatalf("got %d %s, want 418 with the mock's data", code, body)
		}
	})

	t.Run("deactivated restores the mock", func(t *testing.T) {
		srv, endpoint := startHTTPTestServer(t, []config.GraphQLMock{getUserMock})
		activateScenario(t, srv, config.Scenario{ID: "s", Patches: []config.MockPatch{{MockID: "get-user", Disabled: true}}})
		srv.scenarios.Deactivate("s")
		if code, body := postJSONQuery(t, endpoint, query, "GetUser"); code != http.StatusOK || !strings.Contains(body, "alice") {
			t.Fatalf("got %d %s, want the mock's data", code, body)
		}
	})
}

func TestE2E_FaultDelayAndBody(t *testing.T) {
	srv, endpoint := startHTTPTestServer(t, []config.GraphQLMock{getUserMock})

	// error_rate 0 means "always" for a directly set fault.
	srv.scenarios.SetDirectFaults(config.ProtocolFaults{GraphQL: &config.HTTPFault{
		Status: http.StatusBadGateway, Body: `{"errors":[{"message":"upstream down"}]}`,
		Delay: config.Duration{Duration: 150 * time.Millisecond},
	}})
	start := time.Now()
	code, body := postJSONQuery(t, endpoint, "query GetUser { user { name } }", "GetUser")
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Errorf("elapsed %v, want >= 150ms fault delay", elapsed)
	}
	if code != http.StatusBadGateway || body != `{"errors":[{"message":"upstream down"}]}` {
		t.Fatalf("got %d %s, want 502 with the fault body", code, body)
	}

	// A delay-only fault (a tiny error_rate that effectively never rolls) still delays the real response.
	srv.scenarios.SetDirectFaults(config.ProtocolFaults{GraphQL: &config.HTTPFault{
		Delay: config.Duration{Duration: 150 * time.Millisecond}, ErrorRate: 1e-12,
	}})
	start = time.Now()
	code, body = postJSONQuery(t, endpoint, "query GetUser { user { name } }", "GetUser")
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Errorf("elapsed %v, want >= 150ms fault delay", elapsed)
	}
	if code != http.StatusOK || !strings.Contains(body, "alice") {
		t.Fatalf("got %d %s, want the mock's data", code, body)
	}
}

var subMock = config.GraphQLMock{
	ID: "sub", OperationType: "subscription", OperationName: "onTick",
	Stream: []config.GraphQLStreamEvent{{Data: `{"data":{"tick":1}}`}},
}

// subscribeOnTick sends connection_init then subscribes to subMock as id "1".
func subscribeOnTick(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{"query": "subscription onTick { tick }", "operationName": "onTick"})
	if err := conn.WriteJSON(graphqlWSMessage{Type: "connection_init"}); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(graphqlWSMessage{ID: "1", Type: "subscribe", Payload: payload}); err != nil {
		t.Fatal(err)
	}
}

func TestE2E_SubscriptionFaultError(t *testing.T) {
	srv, conn := startSubTestServer(t, []config.GraphQLMock{subMock})
	srv.scenarios.SetDirectFaults(config.ProtocolFaults{GraphQL: &config.HTTPFault{Body: "broker unavailable"}})
	subscribeOnTick(t, conn)
	if msg := readWSMessage(t, conn); msg.Type != "connection_ack" {
		t.Fatalf("got %+v, want connection_ack", msg)
	}
	msg := readWSMessage(t, conn)
	if msg.ID != "1" || msg.Type != "error" || !strings.Contains(string(msg.Payload), "broker unavailable") {
		t.Fatalf("got %+v (%s), want error with the fault body", msg, msg.Payload)
	}
}

func TestE2E_SubscriptionFaultDelay(t *testing.T) {
	srv, conn := startSubTestServer(t, []config.GraphQLMock{subMock})
	srv.scenarios.SetDirectFaults(config.ProtocolFaults{GraphQL: &config.HTTPFault{
		Delay: config.Duration{Duration: 150 * time.Millisecond}, ErrorRate: 1e-12,
	}})
	start := time.Now()
	subscribeOnTick(t, conn)
	_ = readWSMessage(t, conn) // connection_ack
	msg := readWSMessage(t, conn)
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Errorf("first event after %v, want >= 150ms fault delay", elapsed)
	}
	if msg.Type != "next" {
		t.Fatalf("got %+v, want next", msg)
	}
}

func TestE2E_SubscriptionDisabledByScenario(t *testing.T) {
	srv, conn := startSubTestServer(t, []config.GraphQLMock{subMock})
	activateScenario(t, srv, config.Scenario{ID: "s", Patches: []config.MockPatch{{MockID: "sub", Disabled: true}}})
	subscribeOnTick(t, conn)
	_ = readWSMessage(t, conn) // connection_ack
	msg := readWSMessage(t, conn)
	if msg.Type != "error" || !strings.Contains(string(msg.Payload), "disabled") {
		t.Fatalf("got %+v (%s), want disabled error", msg, msg.Payload)
	}
}
