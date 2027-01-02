package memcachedserver

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// dialMemcachedWire starts a server for mocks (and sc, when non-nil) and
// returns a client connection, once the server accepts connections.
func dialMemcachedWire(t *testing.T, mocks []config.MemcachedMock, sc *scenarios.Store) (net.Conn, *bufio.Reader) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	if sc == nil {
		sc = scenarios.New(nil)
	}
	srv := New(&config.MemcachedConfig{Enabled: true, Port: port, Mocks: mocks}, state.New(), sc, logger.New(100))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck

	deadline := time.Now().Add(3 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err == nil {
			t.Cleanup(func() { _ = conn.Close() })
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			return conn, bufio.NewReader(conn)
		}
		if time.Now().After(deadline) {
			t.Fatalf("memcached server never accepted connections: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func mcSend(t *testing.T, conn net.Conn, raw string) {
	t.Helper()
	if _, err := conn.Write([]byte(raw)); err != nil {
		t.Fatalf("write %q: %v", raw, err)
	}
}

func mcLine(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	return strings.TrimRight(line, "\r\n")
}

// TestMemcached_Wire_CustomStatuses checks response.status is what each
// storage and delete command answers — using statuses other than the
// defaults (STORED/DELETED), which alone can't show it is honoured.
func TestMemcached_Wire_CustomStatuses(t *testing.T) {
	conn, r := dialMemcachedWire(t, []config.MemcachedMock{
		{ID: "set", Command: "set", Key: "full:*", Response: config.MemcachedResponse{Status: "SERVER_ERROR out of memory storing object"}},
		{ID: "add", Command: "add", Key: "*", Response: config.MemcachedResponse{Status: "NOT_STORED"}},
		{ID: "replace", Command: "replace", Key: "*", Response: config.MemcachedResponse{Status: "NOT_STORED"}},
		{ID: "cas", Command: "cas", Key: "*", Response: config.MemcachedResponse{Status: "EXISTS"}},
		{ID: "delete", Command: "delete", Key: "gone:*", Response: config.MemcachedResponse{Status: "NOT_FOUND"}},
	}, nil)

	for _, tc := range []struct{ req, want string }{
		{"set full:1 0 0 3\r\nabc\r\n", "SERVER_ERROR out of memory storing object"},
		{"set other 0 0 3\r\nabc\r\n", "STORED"},
		{"add k 0 0 1\r\nx\r\n", "NOT_STORED"},
		{"replace k 0 0 1\r\nx\r\n", "NOT_STORED"},
		{"cas k 0 0 1 99\r\nx\r\n", "EXISTS"},
		{"append k 0 0 1\r\nx\r\n", "STORED"},
		{"delete gone:1\r\n", "NOT_FOUND"},
		{"delete kept\r\n", "DELETED"},
	} {
		mcSend(t, conn, tc.req)
		if got := mcLine(t, r); got != tc.want {
			t.Errorf("%q -> %q, want %q", tc.req, got, tc.want)
		}
	}
}

// TestMemcached_Wire_NoReply checks noreply suppresses the reply of storage,
// cas and mutation commands: the next reply read is the version's.
func TestMemcached_Wire_NoReply(t *testing.T) {
	conn, r := dialMemcachedWire(t, []config.MemcachedMock{
		{ID: "set", Command: "set", Key: "*", Response: config.MemcachedResponse{Status: "NOT_STORED"}},
	}, nil)
	mcSend(t, conn, "set a 0 0 2 noreply\r\nhi\r\n"+
		"cas a 0 0 2 7 noreply\r\nhi\r\n"+
		"delete a noreply\r\n"+
		"incr n 1 noreply\r\n"+
		"touch a 10 noreply\r\n"+
		"version\r\n")
	if got := mcLine(t, r); !strings.HasPrefix(got, "VERSION ") {
		t.Fatalf("first reply = %q, want VERSION (a noreply command answered)", got)
	}
}

// TestMemcached_Wire_IncrDecr checks incr/decr answer NOT_FOUND by default,
// a mock's value as the new number, or its status when set.
func TestMemcached_Wire_IncrDecr(t *testing.T) {
	conn, r := dialMemcachedWire(t, []config.MemcachedMock{
		{ID: "incr", Command: "incr", Key: "hits", Response: config.MemcachedResponse{Value: "43"}},
		{ID: "decr", Command: "decr", Key: "stock", Response: config.MemcachedResponse{Status: "CLIENT_ERROR cannot increment or decrement non-numeric value"}},
	}, nil)
	for _, tc := range []struct{ req, want string }{
		{"incr hits 1", "43"},
		{"decr stock 1", "CLIENT_ERROR cannot increment or decrement non-numeric value"},
		{"incr missing 1", "NOT_FOUND"},
		{"decr missing 1", "NOT_FOUND"},
		{"touch any 10", "TOUCHED"},
	} {
		mcSend(t, conn, tc.req+"\r\n")
		if got := mcLine(t, r); got != tc.want {
			t.Errorf("%q -> %q, want %q", tc.req, got, tc.want)
		}
	}
}

// TestMemcached_Wire_MultiGetFlagsAndGets checks a multi-key get returns a
// VALUE (with the mock's flags) for each mocked key in request order, skips
// the rest, and gets adds a CAS unique.
func TestMemcached_Wire_MultiGetFlagsAndGets(t *testing.T) {
	conn, r := dialMemcachedWire(t, []config.MemcachedMock{
		{ID: "a", Command: "get", Key: "a", Response: config.MemcachedResponse{Value: "alpha", Flags: 42}},
		{ID: "c", Command: "get", Key: "c*", Response: config.MemcachedResponse{Value: "charlie"}},
	}, nil)

	mcSend(t, conn, "get a b c1\r\n")
	want := []string{"VALUE a 42 5", "alpha", "VALUE c1 0 7", "charlie", "END"}
	for _, w := range want {
		if got := mcLine(t, r); got != w {
			t.Fatalf("get reply line = %q, want %q", got, w)
		}
	}

	mcSend(t, conn, "gets a\r\n")
	for _, w := range []string{"VALUE a 42 5 1", "alpha", "END"} {
		if got := mcLine(t, r); got != w {
			t.Fatalf("gets reply line = %q, want %q", got, w)
		}
	}
}

// TestMemcached_Wire_FaultOnSetKeepsStreamInSync checks a fault on a
// storage command still consumes its data block, so the block isn't then
// parsed as a command (which used to add a stray ERROR reply).
func TestMemcached_Wire_FaultOnSetKeepsStreamInSync(t *testing.T) {
	sc := scenarios.New(nil)
	conn, r := dialMemcachedWire(t, nil, sc)
	sc.SetDirectFaults(config.ProtocolFaults{Memcached: &config.MemcachedFault{ErrorRate: 1, Message: "boom"}})
	mcSend(t, conn, "set k 0 0 5\r\nhello\r\n")
	if got := mcLine(t, r); got != "SERVER_ERROR boom" {
		t.Fatalf("faulted set -> %q, want SERVER_ERROR boom", got)
	}
	sc.ClearDirectFaults()
	mcSend(t, conn, "version\r\n")
	if got := mcLine(t, r); !strings.HasPrefix(got, "VERSION ") {
		t.Fatalf("reply after faulted set = %q, want VERSION (data block was read as a command)", got)
	}
}

// TestMemcached_Wire_BadDataLength checks a non-numeric length is a client
// error, and an oversized block is refused and skipped.
func TestMemcached_Wire_BadDataLength(t *testing.T) {
	conn, r := dialMemcachedWire(t, nil, nil)
	mcSend(t, conn, fmt.Sprintf("set big 0 0 %d\r\n%s\r\nversion\r\n", maxValueBytes+1, strings.Repeat("x", maxValueBytes+1)))
	if got := mcLine(t, r); got != "SERVER_ERROR object too large for cache" {
		t.Fatalf("oversized set -> %q", got)
	}
	if got := mcLine(t, r); !strings.HasPrefix(got, "VERSION ") {
		t.Fatalf("reply after oversized set = %q, want VERSION", got)
	}

	mcSend(t, conn, "set k 0 0 five\r\n")
	if got := mcLine(t, r); got != "CLIENT_ERROR bad command line format" {
		t.Fatalf("non-numeric length -> %q", got)
	}
}
