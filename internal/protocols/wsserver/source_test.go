package wsserver_test

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/wsserver"
	"github.com/dever-labs/mockly/internal/state"
)

// A pack's WebSocket mock is logged with its pack, on connect and for
// every message it answers: that is what a per-pack call count reads.
func TestWSServer_LogsTheMatchedMocksSource(t *testing.T) {
	const pack = "reg.example/acme/chat"
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	log := logger.New(100)
	srv := wsserver.New(&config.WebSocketConfig{Enabled: true, Port: port, Mocks: []config.WebSocketMock{{
		ID: "chat", Source: pack, Path: "/ws",
		OnMessage: []config.WebSocketRule{{Match: "ping", Respond: "pong"}},
	}}}, state.New(), nil, log)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck

	conn := dialWS(t, fmt.Sprintf("ws://127.0.0.1:%d/ws", port), nil)
	defer conn.Close() //nolint:errcheck
	if err := conn.WriteMessage(1, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, msg, err := conn.ReadMessage(); err != nil || string(msg) != "pong" {
		t.Fatalf("reply %q, %v", msg, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(log.EntriesByMockID("websocket", pack, "chat")) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := log.EntriesByMockID("websocket", pack, "chat")
	if len(got) != 2 || got[0].Method != "" || got[1].Method != "MESSAGE" {
		t.Fatalf("entries for the pack's mock = %+v, want the connect and the message", got)
	}
	if n := len(log.EntriesByMockID("websocket", "", "chat")); n != 0 {
		t.Fatalf("%d entries logged as a local mock's", n)
	}
}
