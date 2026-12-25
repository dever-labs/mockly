package config

import (
	"strings"
	"testing"
)

// TestValidateReportsEveryBadWebSocketPath: one error per mock that cannot be
// served, not just the first — and none for the good ones between them.
func TestValidateReportsEveryBadWebSocketPath(t *testing.T) {
	cfg := &Config{}
	cfg.Protocols.WebSocket = &WebSocketConfig{Enabled: true, Port: 8081, Mocks: []WebSocketMock{
		{ID: "no-slash", Path: "chat"},
		{ID: "ok", Path: "/chat"},
		{ID: "bad-pattern", Path: "/x/*/y"},
		{ID: "ok2", Path: "/rooms/{id}"},
		{ID: "empty", Path: ""},
	}}
	var got []string
	for _, err := range Validate(cfg) {
		if strings.Contains(err.Error(), "protocols.websocket.mocks[") {
			got = append(got, err.Error())
		}
	}
	want := []string{`protocols.websocket.mocks[0] ("no-slash"): path "chat" must start with "/"`, `protocols.websocket.mocks[2] ("bad-pattern"): path "/x/*/y" is not a valid routing pattern`, `protocols.websocket.mocks[4] ("empty"): path "" must start with "/"`}
	if len(got) != len(want) {
		t.Fatalf("errors = %q, want %d", got, len(want))
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("error %d = %s\nwant %s…", i, got[i], want[i])
		}
	}
	// A disabled WebSocket server is not validated.
	cfg.Protocols.WebSocket.Enabled = false
	for _, err := range Validate(cfg) {
		if strings.Contains(err.Error(), "protocols.websocket.mocks[") {
			t.Errorf("disabled websocket: %v", err)
		}
	}
}
