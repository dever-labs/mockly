package grpcserver_test

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/grpcserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// TestGRPCServer_StateCondition checks that a mock only answers while its
// state condition holds, falling through to the next mock for the method
// (and to Unimplemented when none applies).
func TestGRPCServer_StateCondition(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	store := state.New()
	srv := grpcserver.New(&config.GRPCConfig{Enabled: true, Port: port, Services: []config.GRPCService{{Mocks: []config.GRPCMock{
		{ID: "vip", Method: "GetUser", State: &config.StateCondition{Key: "tier", Value: "vip"}, Response: map[string]interface{}{"tier": "vip"}},
		{ID: "basic", Method: "GetUser", State: &config.StateCondition{Key: "tier", Value: "basic"}, Response: map[string]interface{}{"tier": "basic"}},
	}}}}, store, scenarios.New(nil), logger.New(10))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck
	addr := net.JoinHostPort("127.0.0.1", itoa(port))
	waitForGRPC(t, addr, 2*time.Second)

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	defer conn.Close() //nolint:errcheck

	call := func() (string, error) {
		var resp []byte
		if err := conn.Invoke(context.Background(), "/example.UserService/GetUser", []byte(`{}`), &resp); err != nil {
			return "", err
		}
		var body map[string]string
		_ = json.Unmarshal(resp, &body)
		return body["tier"], nil
	}

	if _, err := call(); status.Code(err) != codes.Unimplemented {
		t.Fatalf("no state set: err = %v, want Unimplemented", err)
	}
	store.Set("tier", "basic")
	if got, err := call(); err != nil || got != "basic" {
		t.Fatalf("tier=basic: got %q, %v", got, err)
	}
	store.Set("tier", "vip")
	if got, err := call(); err != nil || got != "vip" {
		t.Fatalf("tier=vip: got %q, %v", got, err)
	}
}
