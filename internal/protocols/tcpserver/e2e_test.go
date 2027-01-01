package tcpserver

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
)

// dialTCP opens a client connection to the test server.
func dialTCP(t *testing.T, port int) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	if err != nil {
		t.Fatalf("dial tcp: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	return conn
}

// exchange writes msg on conn and returns the reply.
func exchange(t *testing.T, conn net.Conn, msg []byte) []byte {
	t.Helper()
	if _, err := conn.Write(msg); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 1024)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read reply to %q: %v", msg, err)
	}
	return buf[:n]
}

func TestTCPServer_PrefixWildcard(t *testing.T) {
	srv, port := newTCPServer([]config.TCPMock{
		{ID: "get", Match: "GET *", Response: "VALUE", Close: true},
		{ID: "any", Match: "*", Response: "FALLBACK", Close: true},
	})
	defer startTCP(t, srv)()

	if got := tcpRoundTrip(t, port, "GET user:42\r\n"); got != "VALUE" {
		t.Errorf("GET prefix: got %q, want VALUE", got)
	}
	if got := tcpRoundTrip(t, port, "SET x 1\r\n"); got != "FALLBACK" {
		t.Errorf("catch-all: got %q, want FALLBACK", got)
	}
}

func TestTCPServer_HexMatch(t *testing.T) {
	srv, port := newTCPServer([]config.TCPMock{
		{ID: "stx", Match: "hex:02 01", Response: "hex:06 00 00", Close: true},
	})
	defer startTCP(t, srv)()

	// hex: matches a prefix, so trailing bytes after 0x02 0x01 still match.
	got := exchange(t, dialTCP(t, port), []byte{0x02, 0x01, 0xff, 0x03})
	if string(got) != "\x06\x00\x00" {
		t.Errorf("got % x, want 06 00 00", got)
	}
}

func TestTCPServer_PersistentConnection(t *testing.T) {
	srv, port := newTCPServer([]config.TCPMock{
		{ID: "ping", Match: "PING", Response: "PONG"},
		{ID: "time", Match: "TIME", Response: "NOW"},
	})
	defer startTCP(t, srv)()

	conn := dialTCP(t, port)
	for i, step := range []struct{ send, want string }{{"PING", "PONG"}, {"TIME", "NOW"}, {"PING", "PONG"}} {
		if got := string(exchange(t, conn, []byte(step.send))); got != step.want {
			t.Fatalf("exchange %d: got %q, want %q", i, got, step.want)
		}
	}
}

func TestTCPServer_MockDelay(t *testing.T) {
	srv, port := newTCPServer([]config.TCPMock{
		{ID: "slow", Match: "PING", Response: "PONG", Close: true, Delay: config.Duration{Duration: 150 * time.Millisecond}},
	})
	defer startTCP(t, srv)()

	start := time.Now()
	got := tcpRoundTrip(t, port, "PING")
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Errorf("reply after %v, want >= 150ms", elapsed)
	}
	if got != "PONG" {
		t.Errorf("got %q, want PONG", got)
	}
}

func TestTCPServer_StateCondition(t *testing.T) {
	srv, port := newTCPServer([]config.TCPMock{
		{ID: "up", Match: "STATUS", Response: "UP", Close: true, State: &config.StateCondition{Key: "svc", Value: "up"}},
		{ID: "down", Match: "STATUS", Response: "DOWN", Close: true},
	})
	defer startTCP(t, srv)()

	if got := tcpRoundTrip(t, port, "STATUS"); got != "DOWN" {
		t.Errorf("state unset: got %q, want DOWN", got)
	}
	srv.store.Set("svc", "up")
	if got := tcpRoundTrip(t, port, "STATUS"); got != "UP" {
		t.Errorf("svc=up: got %q, want UP", got)
	}
}

// TestTCPServer_LiteralStarViaRegex: a trailing "*" is a wildcard, so a
// literal trailing "*" is matched with a regex.
func TestTCPServer_LiteralStarViaRegex(t *testing.T) {
	srv, port := newTCPServer([]config.TCPMock{
		{ID: "literal", Match: `re:^PING\*$`, Response: "STAR", Close: true},
		{ID: "other", Match: "*", Response: "OTHER", Close: true},
	})
	defer startTCP(t, srv)()

	if got := tcpRoundTrip(t, port, "PING*"); got != "STAR" {
		t.Errorf("PING*: got %q, want STAR", got)
	}
	if got := tcpRoundTrip(t, port, "PINGX"); got != "OTHER" {
		t.Errorf("PINGX: got %q, want OTHER", got)
	}
}

func TestTCPServer_PrefixWildcardWithState(t *testing.T) {
	srv, port := newTCPServer([]config.TCPMock{
		{ID: "maint", Match: "GET *", Response: "MAINTENANCE", Close: true, State: &config.StateCondition{Key: "mode", Value: "maint"}},
		{ID: "get", Match: "GET *", Response: "VALUE", Close: true},
	})
	defer startTCP(t, srv)()

	if got := tcpRoundTrip(t, port, "GET k"); got != "VALUE" {
		t.Errorf("state unset: got %q, want VALUE", got)
	}
	srv.store.Set("mode", "maint")
	if got := tcpRoundTrip(t, port, "GET k"); got != "MAINTENANCE" {
		t.Errorf("mode=maint: got %q, want MAINTENANCE", got)
	}
}
