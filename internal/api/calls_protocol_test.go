package api_test

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/wsserver"
)

// TestAPI_HTTPCallsIgnoreOtherProtocols: a mock id is unique only within
// one protocol of one source. A local HTTP mock "x" shares the request log
// with a local WebSocket mock "x" and a pack's WebSocket mock "x". The
// WebSocket server used to log no matched_source (so the pack's calls were
// counted as local ones), and /api/calls/http/{id}, its /wait and its DELETE
// went by source and id alone, so every WebSocket call was reported, waited
// on and cleared as a call of the HTTP mock.
func TestAPI_HTTPCallsIgnoreOtherProtocols(t *testing.T) {
	a := startPackAPI(t, &config.Config{PackServers: []config.PackServer{{Source: testPack}}}, nil)
	a.http.mocks = []config.HTTPMock{{ID: "x"}}
	a.http.callCounts = map[string]int64{"x": 1}
	a.log.Log(logger.Entry{Protocol: "http", Path: "/local-http", MatchedID: "x"})

	// A real WebSocket server sharing the API's log.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	ws := wsserver.New(&config.WebSocketConfig{Enabled: true, Port: port, Mocks: []config.WebSocketMock{
		{ID: "x", Path: "/local-ws", OnConnect: &config.WebSocketAction{Send: "local"}},
		{ID: "x", Source: testPack, Path: "/pack-ws", OnConnect: &config.WebSocketAction{Send: "pack"}},
	}}, a.store, a.scenarios, a.log)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go ws.Start(ctx) //nolint:errcheck
	for _, path := range []string{"/local-ws", "/pack-ws"} {
		dialWS(t, port, path)
	}
	deadline := time.Now().Add(5 * time.Second)
	for wsEntries(a.log) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("websocket entries logged: %d, want 2", wsEntries(a.log))
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The WebSocket server says which pack its mock came from.
	a.want(t, "GET", "/api/logs?matched_id=x"+strings.Replace(testPackQ, "?", "&", 1), "", 200, "/pack-ws")

	body := a.want(t, "GET", "/api/calls/http/x", "", 200, "/local-http")
	if strings.Contains(body, "-ws") {
		t.Errorf("GET /api/calls/http/x = %s, want the HTTP call only", body)
	}
	if body := a.want(t, "GET", "/api/calls/http/x"+testPackQ, "", 200); strings.Contains(body, "-ws") {
		t.Errorf("GET /api/calls/http/x?pack= = %s, want no calls", body)
	}
	a.want(t, "POST", "/api/calls/http/x/wait", `{"count":2,"timeout":"100ms"}`, 408, `"got":1`)

	a.want(t, "DELETE", "/api/calls/http/x", "", 200)
	if n := wsEntries(a.log); n != 2 {
		t.Errorf("after DELETE /api/calls/http/x: %d websocket entries, want both kept", n)
	}
	if n := len(a.log.EntriesByMockID("http", "", "x")); n != 0 {
		t.Errorf("after DELETE /api/calls/http/x: %d http entries, want 0", n)
	}
}

func wsEntries(l *logger.Logger) int {
	n := 0
	for _, e := range l.Entries() {
		if e.Protocol == "websocket" {
			n++
		}
	}
	return n
}

func dialWS(t *testing.T, port int, path string) {
	t.Helper()
	url := fmt.Sprintf("ws://127.0.0.1:%d%s", port, path)
	d := websocket.Dialer{HandshakeTimeout: 2 * time.Second}
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, resp, err := d.Dial(url, nil)
		if resp != nil && resp.Body != nil {
			resp.Body.Close() //nolint:errcheck,gosec // test
		}
		if err == nil {
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, _, _ = conn.ReadMessage()
			conn.Close() //nolint:errcheck,gosec // test
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("dial %s: %v", url, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
