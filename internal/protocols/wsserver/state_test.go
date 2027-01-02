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

// startStateServer starts a server with mocks on a free port and returns it
// with its base URL.
func startStateServer(t *testing.T, store *state.Store, mocks []config.WebSocketMock) (*wsserver.Server, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	srv := wsserver.New(&config.WebSocketConfig{Enabled: true, Port: port, Mocks: mocks}, store, nil, logger.New(10))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck
	return srv, fmt.Sprintf("ws://127.0.0.1:%d", port)
}

// readGreeting dials path and returns the on_connect message.
func readGreeting(t *testing.T, base, path string) string {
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

// TestWSServer_DuplicatePath_FirstWins: of two mocks on one path without
// state conditions, the first in list order serves, as for HTTP mocks.
func TestWSServer_DuplicatePath_FirstWins(t *testing.T) {
	_, base := startStateServer(t, state.New(), []config.WebSocketMock{
		{ID: "first", Path: "/dup", OnConnect: &config.WebSocketAction{Send: "first"}},
		{ID: "second", Path: "/dup", OnConnect: &config.WebSocketAction{Send: "second"}},
	})
	if got := readGreeting(t, base, "/dup"); got != "first" {
		t.Errorf("got %q, want first", got)
	}
}

// TestWSServer_APIAddedMockAtExistingPath: the management API appends a new
// mock (SetMocks with the current list plus the new one), so at a path a
// config mock already serves, the config mock keeps serving; a state
// condition on the config mock lets the added one take over.
func TestWSServer_APIAddedMockAtExistingPath(t *testing.T) {
	store := state.New()
	srv, base := startStateServer(t, store, []config.WebSocketMock{
		{ID: "config", Path: "/feed", OnConnect: &config.WebSocketAction{Send: "config"}},
		{ID: "gated", Path: "/gated", State: &config.StateCondition{Key: "mode", Value: "live"}, OnConnect: &config.WebSocketAction{Send: "gated"}},
	})
	srv.SetMocks(append(srv.GetMocks(),
		config.WebSocketMock{ID: "added", Path: "/feed", OnConnect: &config.WebSocketAction{Send: "added"}},
		config.WebSocketMock{ID: "added-gated", Path: "/gated", OnConnect: &config.WebSocketAction{Send: "added-gated"}},
	))
	if got := readGreeting(t, base, "/feed"); got != "config" {
		t.Errorf("/feed: got %q, want config (first match wins)", got)
	}
	if got := readGreeting(t, base, "/gated"); got != "added-gated" {
		t.Errorf("/gated with state unset: got %q, want added-gated", got)
	}
	store.Set("mode", "live")
	if got := readGreeting(t, base, "/gated"); got != "gated" {
		t.Errorf("/gated with mode=live: got %q, want gated", got)
	}
}

// TestWSServer_StateChangeKeepsOpenConnection: state is only checked at
// connect; an open connection keeps its mock after the state changes.
func TestWSServer_StateChangeKeepsOpenConnection(t *testing.T) {
	store := state.New()
	store.Set("mode", "a")
	_, base := startStateServer(t, store, []config.WebSocketMock{
		{ID: "a", Path: "/s", State: &config.StateCondition{Key: "mode", Value: "a"}, OnMessage: []config.WebSocketRule{{Match: "ping", Respond: "from-a"}}},
		{ID: "b", Path: "/s", State: &config.StateCondition{Key: "mode", Value: "b"}, OnMessage: []config.WebSocketRule{{Match: "ping", Respond: "from-b"}}},
	})
	conn := dialWS(t, base+"/s", nil)
	defer conn.Close() //nolint:errcheck

	store.Set("mode", "b")
	if err := conn.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(msg) != "from-a" {
		t.Errorf("open connection answered %q, want from-a", msg)
	}
	// A new connection gets the mock the new state selects.
	conn2 := dialWS(t, base+"/s", nil)
	defer conn2.Close() //nolint:errcheck
	if err := conn2.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, msg, err = conn2.ReadMessage(); err != nil || string(msg) != "from-b" {
		t.Errorf("new connection answered %q (%v), want from-b", msg, err)
	}
}
