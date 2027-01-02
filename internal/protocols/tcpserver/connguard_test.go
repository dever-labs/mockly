package tcpserver

import (
	"net"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
)

// panicConn is a connection whose Read panics, standing in for a handler
// bug.
type panicConn struct{ net.Conn }

func (panicConn) Read([]byte) (int, error) { panic("boom") }

// TestTCPServer_PanicInHandlerIsContained: a panic handling one connection
// closes that connection and is logged; it doesn't take the process down
// (an unrecovered panic on the handler goroutine would crash the test
// binary), and the server keeps answering other connections.
func TestTCPServer_PanicInHandlerIsContained(t *testing.T) {
	srv, port := newTCPServer([]config.TCPMock{{ID: "m1", Match: "PING", Response: "PONG", Close: true}})
	stop := startTCP(t, srv)
	defer stop()

	a, b := net.Pipe()
	defer b.Close() //nolint:errcheck
	handled := make(chan struct{})
	go func() {
		defer close(handled)
		srv.handleConn(panicConn{a})
	}()
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("the panicking handler never returned")
	}
	if _, err := b.Write([]byte("x")); err == nil {
		t.Error("the panicking connection was not closed")
	}
	found := false
	for _, e := range srv.log.Entries() {
		found = found || e.Method == "PANIC" && e.Protocol == "tcp"
	}
	if !found {
		t.Errorf("no PANIC entry in the request log: %+v", srv.log.Entries())
	}
	if got := tcpRoundTrip(t, port, "PING"); got != "PONG" {
		t.Errorf("after a panic: got %q, want PONG", got)
	}
}
