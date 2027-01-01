package wsserver_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/wsserver"
	"github.com/dever-labs/mockly/internal/state"
)

// TestWSServer_StateCondition checks that a mock's state condition decides,
// at connect time, which of the mocks sharing a path serves the connection,
// and that the connection is refused when none of them applies.
func TestWSServer_StateCondition(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	store := state.New()
	srv := wsserver.New(&config.WebSocketConfig{Enabled: true, Port: port, Mocks: []config.WebSocketMock{
		{ID: "online", Path: "/feed", State: &config.StateCondition{Key: "mode", Value: "online"}, OnConnect: &config.WebSocketAction{Send: "online"}},
		{ID: "maintenance", Path: "/feed", State: &config.StateCondition{Key: "mode", Value: "maintenance"}, OnConnect: &config.WebSocketAction{Send: "maintenance"}},
		{ID: "gated", Path: "/admin", State: &config.StateCondition{Key: "admin", Value: "yes"}, OnConnect: &config.WebSocketAction{Send: "admin"}},
	}}, store, nil, logger.New(10))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck
	base := fmt.Sprintf("ws://127.0.0.1:%d", port)

	greeting := func(path string) string {
		t.Helper()
		conn := dialWS(t, base+path, nil)
		defer conn.Close() //nolint:errcheck
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, msg, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read on_connect: %v", err)
		}
		return string(msg)
	}

	store.Set("mode", "online")
	if got := greeting("/feed"); got != "online" {
		t.Errorf("mode=online: got %q", got)
	}
	store.Set("mode", "maintenance")
	if got := greeting("/feed"); got != "maintenance" {
		t.Errorf("mode=maintenance: got %q", got)
	}

	// No mock on /admin applies: the upgrade is refused with 404.
	_, resp, err := websocket.DefaultDialer.Dial(base+"/admin", nil)
	if !errors.Is(err, websocket.ErrBadHandshake) || resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("dial /admin without state: err=%v resp=%v, want a 404 bad handshake", err, resp)
	}
	store.Set("admin", "yes")
	if got := greeting("/admin"); got != "admin" {
		t.Errorf("admin=yes: got %q", got)
	}
}
