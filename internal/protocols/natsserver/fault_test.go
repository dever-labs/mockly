package natsserver_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	nats "github.com/nats-io/nats.go"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/natsserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// startFaultServer boots a server with a request/reply mock on svc.ping and
// a pub/sub reaction on orders.created -> orders.ack, using sc for faults,
// and returns a connected client.
func startFaultServer(t *testing.T, sc *scenarios.Store) *nats.Conn {
	t.Helper()
	cfg := &config.NATSConfig{Enabled: true, Port: freePort(t), Mocks: []config.NATSMock{
		{ID: "ping", Subject: "svc.ping", Response: &config.NATSResponse{Payload: "pong"}},
		{ID: "ack", Subject: "orders.created", Response: &config.NATSResponse{Subject: "orders.ack", Payload: "ack"}},
	}}
	srv := natsserver.New(cfg, state.New(), sc, logger.New(100))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start(ctx) }()
	select {
	case <-srv.Ready():
	case err := <-errCh:
		t.Fatalf("server exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("nats server never became ready")
	}
	nc, err := nats.Connect(fmt.Sprintf("nats://127.0.0.1:%d", cfg.Port))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(nc.Close)
	return nc
}

func requestPing(nc *nats.Conn, timeout time.Duration) (string, error) {
	reply, err := nc.Request("svc.ping", []byte("ping"), timeout)
	if err != nil {
		return "", err
	}
	return string(reply.Data), nil
}

func TestNATSServer_GlobalFault_DropsReplyAndReaction(t *testing.T) {
	sc := scenarios.New(nil)
	nc := startFaultServer(t, sc)

	acks := make(chan *nats.Msg, 4)
	sub, err := nc.Subscribe("orders.ack", func(m *nats.Msg) { acks <- m })
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Unsubscribe() //nolint:errcheck

	// error_rate 0 on a direct fault means "always".
	sc.SetDirectFaults(config.ProtocolFaults{NATS: &config.NATSFault{}})
	if _, err := requestPing(nc, 300*time.Millisecond); !errors.Is(err, nats.ErrTimeout) {
		t.Fatalf("request under fault: err = %v, want a timeout (reply dropped)", err)
	}
	if err := nc.Publish("orders.created", []byte("o-1")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	select {
	case m := <-acks:
		t.Fatalf("reaction %q published under fault, want it dropped", m.Data)
	case <-time.After(300 * time.Millisecond):
	}

	sc.ClearDirectFaults()
	if got, err := requestPing(nc, 2*time.Second); err != nil || got != "pong" {
		t.Fatalf("request after clearing fault: %q, %v", got, err)
	}
	if err := nc.Publish("orders.created", []byte("o-2")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	select {
	case m := <-acks:
		if string(m.Data) != "ack" {
			t.Errorf("reaction = %q, want ack", m.Data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no reaction after clearing fault")
	}
}

func TestNATSServer_GlobalFault_Delay(t *testing.T) {
	sc := scenarios.New(nil)
	nc := startFaultServer(t, sc)

	// A tiny error_rate never rolls in practice: only the delay applies.
	sc.SetDirectFaults(config.ProtocolFaults{NATS: &config.NATSFault{
		Delay: config.Duration{Duration: 200 * time.Millisecond}, ErrorRate: 1e-12,
	}})
	start := time.Now()
	got, err := requestPing(nc, 2*time.Second)
	if err != nil || got != "pong" {
		t.Fatalf("request: %q, %v", got, err)
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond {
		t.Errorf("reply after %v, want >= 200ms fault delay", elapsed)
	}
}

func TestNATSServer_ScenarioFault(t *testing.T) {
	sc := scenarios.New([]config.Scenario{{
		ID:     "nats-down",
		Faults: &config.ProtocolFaults{NATS: &config.NATSFault{ErrorRate: 1}},
	}})
	nc := startFaultServer(t, sc)

	if got, err := requestPing(nc, 2*time.Second); err != nil || got != "pong" {
		t.Fatalf("request before scenario: %q, %v", got, err)
	}
	if !sc.Activate("nats-down") {
		t.Fatal("activate scenario failed")
	}
	if _, err := requestPing(nc, 300*time.Millisecond); !errors.Is(err, nats.ErrTimeout) {
		t.Fatalf("request with scenario active: err = %v, want a timeout", err)
	}
	sc.Deactivate("nats-down")
	if got, err := requestPing(nc, 2*time.Second); err != nil || got != "pong" {
		t.Fatalf("request after scenario: %q, %v", got, err)
	}
}
