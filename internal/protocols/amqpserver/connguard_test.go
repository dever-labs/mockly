package amqpserver

import (
	"net"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
)

// panicConn is a connection whose Read panics, standing in for a handler
// bug.
type panicConn struct{ net.Conn }

func (panicConn) Read([]byte) (int, error) { panic("boom") }

// TestAMQPServer_PanicInHandlerIsContained: a panic handling a connection
// closes it and is logged instead of taking the process down (an
// unrecovered panic here would crash the test binary).
func TestAMQPServer_PanicInHandlerIsContained(t *testing.T) {
	log := logger.New(10)
	srv := New(&config.AMQPConfig{Enabled: true}, nil, nil, log)
	a, b := net.Pipe()
	defer b.Close() //nolint:errcheck
	srv.handleConn(panicConn{a})
	if _, err := b.Write([]byte("x")); err == nil {
		t.Error("the panicking connection was not closed")
	}
	if e := log.Entries(); len(e) != 1 || e[0].Method != "PANIC" || e[0].Protocol != "amqp" {
		t.Errorf("request log = %+v, want one amqp PANIC entry", e)
	}
}
