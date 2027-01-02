package natsserver

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	nats "github.com/nats-io/nats.go"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// holdUntilPing is the internal mock client's connection with the server's
// processing of its SUBs made as late as the client allows: while armed it
// holds back everything the client writes until the client sends a PING
// (what nats.Conn.Flush does), then writes it all and disarms. Without a
// Flush the client's SUBs stay held, so the server never registers them.
type holdUntilPing struct {
	net.Conn
	mu    sync.Mutex
	armed bool
	// connected is set once the connect handshake's PING went through.
	connected bool
	held      []byte
}

func (c *holdUntilPing) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ping := bytes.Contains(b, []byte("PING\r\n"))
	if !c.connected {
		c.connected = ping
		c.armed = ping // hold what follows the handshake: the mock SUBs
		return c.Conn.Write(b)
	}
	if !c.armed {
		return c.Conn.Write(b)
	}
	c.held = append(c.held, b...)
	if !ping {
		return len(b), nil
	}
	c.armed = false
	out := c.held
	c.held = nil
	if _, err := c.Conn.Write(out); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (c *holdUntilPing) arm() {
	c.mu.Lock()
	c.armed = true
	c.mu.Unlock()
}

// TestNATS_ReadyMeansSubscribed checks that once Ready is closed, and once
// SetMocks returns, the server has registered the mock subscriptions: a
// request right then gets the mock's reply, not "no responders". The
// internal client's writes are held back until it flushes, so the test
// fails deterministically without that flush.
func TestNATS_ReadyMeansSubscribed(t *testing.T) {
	// Queue-grouped mocks get a subscription each, so after a reload
	// that isn't flushed the new subject has no subscriber at all on the
	// server (a plain mock shares the ">" catch-all, which would leave the
	// old one registered and the request timing out instead).
	reply := func(id, subject, payload string) config.NATSMock {
		return config.NATSMock{ID: id, Subject: subject, QueueGroup: "workers", Response: &config.NATSResponse{Payload: payload}}
	}
	s := New(&config.NATSConfig{Enabled: true, Port: -1, Mocks: []config.NATSMock{reply("a", "svc.a", "from a")}},
		state.New(), scenarios.New(nil), logger.New(100))
	var conn *holdUntilPing
	s.wrapConn = func(c net.Conn) net.Conn {
		conn = &holdUntilPing{Conn: c}
		return conn
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- s.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-errCh
	})
	select {
	case <-s.Ready():
	case err := <-errCh:
		t.Fatalf("server exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("nats server never became ready")
	}

	nc, err := nats.Connect(fmt.Sprintf("nats://127.0.0.1:%d", s.ns.Addr().(*net.TCPAddr).Port))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(nc.Close)
	request := func(subject, want string) {
		t.Helper()
		msg, err := nc.Request(subject, nil, 5*time.Second)
		if err != nil {
			t.Fatalf("request %s: %v", subject, err)
		}
		if string(msg.Data) != want {
			t.Fatalf("request %s = %q, want %q", subject, msg.Data, want)
		}
	}
	request("svc.a", "from a")

	conn.arm()
	s.SetMocks([]config.NATSMock{reply("a", "svc.a", "from a"), reply("b", "svc.b.q", "from b")})
	request("svc.b.q", "from b")
}
