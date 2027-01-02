package memcachedserver

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// FuzzHandleConn checks no command stream can panic the command parser.
// The connection is driven through net.Pipe; a panic reaches the fuzzer
// because handleConn is called directly (its connguard.Recover would
// otherwise hide it, so the fuzzer checks the recovered-panic log).
func FuzzHandleConn(f *testing.F) {
	for _, seed := range []string{
		"get a b c\r\n", "gets a\r\n", "set k 0 0 5\r\nhello\r\n", "cas k 0 0 1 9 noreply\r\nx\r\n",
		"set k 0 0 -1\r\n", "set k 0 0 five\r\n", "incr n 1\r\n", "delete\r\n", "touch k\r\n", "set\r\n",
		"stats\r\nversion\r\nflush_all\r\nquit\r\n", "\r\n\r\n", "append k 0 0 99999999\r\n",
	} {
		f.Add(seed)
	}
	log := logger.New(10)
	srv := New(&config.MemcachedConfig{Mocks: []config.MemcachedMock{
		{ID: "g", Command: "get", Key: "*", Response: config.MemcachedResponse{Value: "v", Flags: 1}},
		{ID: "i", Command: "incr", Key: "n", Response: config.MemcachedResponse{Value: "2"}},
	}}, state.New(), scenarios.New(nil), log)
	f.Fuzz(func(t *testing.T, input string) {
		client, server := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.handleConn(server)
		}()
		go func() { _, _ = io.Copy(io.Discard, client) }()
		_ = client.SetWriteDeadline(time.Now().Add(time.Second))
		_, _ = client.Write([]byte(input))
		_ = client.Close()
		<-done
		for _, e := range log.Entries() {
			if e.Method == "PANIC" {
				t.Fatalf("handler panicked on %q: %s", input, e.Body)
			}
		}
	})
}
