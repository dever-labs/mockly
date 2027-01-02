package imapserver_test

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/imapserver"
	"github.com/dever-labs/mockly/internal/scenarios"
)

func wireMailboxes() []config.IMAPMailbox {
	return []config.IMAPMailbox{{
		ID:   "inbox",
		Name: "INBOX",
		Messages: []config.IMAPMessage{
			{SeqNum: 1, UID: 101, From: "alice@example.com", To: "me@example.com", Subject: "Invoice March", Body: "Please pay", Flags: []string{`\Seen`}},
			{SeqNum: 2, UID: 102, From: "bob@example.com", To: "me@example.com", Subject: "Lunch?", Body: "Pizza at noon", Flags: []string{`\Flagged`}},
			{SeqNum: 3, UID: 103, From: "Alice <alice@example.com>", To: "team@example.com", Subject: "Invoice April", Body: "Overdue"},
		},
	}}
}

// dialIMAPWire starts a server and returns a connection past the greeting,
// once the server accepts connections.
func dialIMAPWire(t *testing.T, users []config.IMAPUser) (net.Conn, *bufio.Reader) {
	t.Helper()
	port := freePort(t)
	srv := imapserver.New(&config.IMAPConfig{Enabled: true, Port: port, Users: users, Mailboxes: wireMailboxes()}, scenarios.New(nil), logger.New(100))
	startServer(t, srv)
	var conn net.Conn
	var err error
	for deadline := time.Now().Add(3 * time.Second); ; {
		if conn, err = net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("dial IMAP: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)
	if banner, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(banner, "* OK") {
		t.Fatalf("banner = %q, %v", banner, err)
	}
	return conn, r
}

// tagged returns the tagged completion line of a response.
func tagged(resp, tag string) string {
	for _, line := range strings.Split(resp, "\r\n") {
		if strings.HasPrefix(line, tag+" ") {
			return line
		}
	}
	return ""
}

// TestIMAP_Wire_SearchCriteria checks SEARCH honours its criteria instead of
// always returning every message.
func TestIMAP_Wire_SearchCriteria(t *testing.T) {
	conn, r := dialIMAPWire(t, nil)
	sendIMAP(t, conn, r, "a1 LOGIN u p\r\n", "a1")
	sendIMAP(t, conn, r, "a2 SELECT INBOX\r\n", "a2")

	for i, tc := range []struct{ criteria, want string }{
		{"ALL", "* SEARCH 1 2 3"},
		{`FROM "alice"`, "* SEARCH 1 3"},
		{`SUBJECT "invoice april"`, "* SEARCH 3"},
		{"UNSEEN", "* SEARCH 2 3"},
		{"SEEN", "* SEARCH 1"},
		{"FLAGGED", "* SEARCH 2"},
		{`BODY pizza`, "* SEARCH 2"},
		{`TEXT "team@"`, "* SEARCH 3"},
		{`NOT FROM alice`, "* SEARCH 2"},
		{`OR SEEN FLAGGED`, "* SEARCH 1 2"},
		{`2:*`, "* SEARCH 2 3"},
		{`UID 101,103`, "* SEARCH 1 3"},
		{`CHARSET UTF-8 (FROM alice UNSEEN)`, "* SEARCH 3"},
		{`SINCE 1-Jan-2020 SUBJECT lunch`, "* SEARCH 2"},
		{`SUBJECT nothing-matches`, "* SEARCH"},
	} {
		tag := fmt.Sprintf("s%d", i)
		resp := sendIMAP(t, conn, r, tag+" SEARCH "+tc.criteria+"\r\n", tag)
		if got := strings.SplitN(resp, "\r\n", 2)[0]; got != tc.want {
			t.Errorf("SEARCH %s -> %q, want %q", tc.criteria, got, tc.want)
		}
		if !strings.HasPrefix(tagged(resp, tag), tag+" OK") {
			t.Errorf("SEARCH %s completion = %q, want OK", tc.criteria, tagged(resp, tag))
		}
	}

	resp := sendIMAP(t, conn, r, "b1 SEARCH FROBNICATE\r\n", "b1")
	if !strings.HasPrefix(tagged(resp, "b1"), "b1 BAD") {
		t.Errorf("unknown key: %q, want BAD", resp)
	}
}

// TestIMAP_Wire_SelectMissingMailbox checks a failed SELECT answers NO and
// closes the previously selected mailbox (RFC 3501 6.3.1).
func TestIMAP_Wire_SelectMissingMailbox(t *testing.T) {
	conn, r := dialIMAPWire(t, nil)
	sendIMAP(t, conn, r, "a1 LOGIN u p\r\n", "a1")
	if resp := sendIMAP(t, conn, r, "a2 SELECT INBOX\r\n", "a2"); !strings.HasPrefix(tagged(resp, "a2"), "a2 OK") {
		t.Fatalf("SELECT INBOX = %q", resp)
	}
	if resp := sendIMAP(t, conn, r, "a3 SELECT Archive\r\n", "a3"); tagged(resp, "a3") != "a3 NO Mailbox not found" {
		t.Fatalf("SELECT Archive = %q, want NO Mailbox not found", resp)
	}
	if resp := sendIMAP(t, conn, r, "a4 FETCH 1 (FLAGS)\r\n", "a4"); strings.Contains(resp, "* 1 FETCH") || !strings.HasPrefix(tagged(resp, "a4"), "a4 NO") {
		t.Errorf("FETCH after a failed SELECT = %q, want NO (no mailbox selected)", resp)
	}
	if resp := sendIMAP(t, conn, r, "a5 SEARCH ALL\r\n", "a5"); !strings.HasPrefix(tagged(resp, "a5"), "a5 NO") {
		t.Errorf("SEARCH after a failed SELECT = %q, want NO", resp)
	}
}

// TestIMAP_Wire_LoginRejected checks wrong credentials get NO and leave the
// session unauthenticated, while the right ones succeed.
func TestIMAP_Wire_LoginRejected(t *testing.T) {
	conn, r := dialIMAPWire(t, []config.IMAPUser{{Username: "alice", Password: "s3cret"}})
	if resp := sendIMAP(t, conn, r, "a1 LOGIN alice wrong\r\n", "a1"); !strings.HasPrefix(tagged(resp, "a1"), "a1 NO") {
		t.Fatalf("LOGIN with a wrong password = %q, want NO", resp)
	}
	if resp := sendIMAP(t, conn, r, "a2 SELECT INBOX\r\n", "a2"); !strings.HasPrefix(tagged(resp, "a2"), "a2 NO") {
		t.Errorf("SELECT after a rejected LOGIN = %q, want NO", resp)
	}
	if resp := sendIMAP(t, conn, r, `a3 LIST "" "*"`+"\r\n", "a3"); strings.Contains(resp, "* LIST") || !strings.HasPrefix(tagged(resp, "a3"), "a3 NO") {
		t.Errorf("LIST after a rejected LOGIN = %q, want NO without mailboxes", resp)
	}
	if resp := sendIMAP(t, conn, r, `a4 LOGIN "alice" "s3cret"`+"\r\n", "a4"); !strings.HasPrefix(tagged(resp, "a4"), "a4 OK") {
		t.Fatalf("LOGIN with the right password = %q, want OK", resp)
	}
	if resp := sendIMAP(t, conn, r, "a5 SELECT INBOX\r\n", "a5"); !strings.Contains(resp, "* 3 EXISTS") {
		t.Errorf("SELECT after LOGIN = %q, want 3 EXISTS", resp)
	}
}

// TestIMAP_Wire_SearchMalformedCriteria checks criteria that end too early
// or nest too deep are answered BAD on a connection that stays usable,
// instead of crashing the server.
func TestIMAP_Wire_SearchMalformedCriteria(t *testing.T) {
	conn, r := dialIMAPWire(t, nil)
	sendIMAP(t, conn, r, "a1 LOGIN u p\r\n", "a1")
	sendIMAP(t, conn, r, "a2 SELECT INBOX\r\n", "a2")
	for i, criteria := range []string{
		"OR", "NOT", "OR ALL", "FROM", "(", "(ALL", ")", "UID", "HEADER subject",
		strings.Repeat("(", 150) + "ALL" + strings.Repeat(")", 150),
		strings.Repeat("NOT ", 150) + "ALL",
	} {
		tag := fmt.Sprintf("m%d", i)
		resp := sendIMAP(t, conn, r, tag+" SEARCH "+criteria+"\r\n", tag)
		if !strings.HasPrefix(tagged(resp, tag), tag+" BAD") {
			t.Errorf("SEARCH %.40s -> %q, want BAD", criteria, resp)
		}
	}
	// Moderate nesting is fine.
	if resp := sendIMAP(t, conn, r, "n1 SEARCH "+strings.Repeat("(", 20)+"FLAGGED"+strings.Repeat(")", 20)+"\r\n", "n1"); !strings.HasPrefix(resp, "* SEARCH 2\r\n") {
		t.Errorf("nested SEARCH = %q, want * SEARCH 2", resp)
	}
}

// TestIMAP_Wire_EmptySearchAndLiteral checks a SEARCH without criteria
// returns every message, and a string sent as a literal (as go-imap and
// MailKit do for non-ASCII text) is honoured after a continuation request.
func TestIMAP_Wire_EmptySearchAndLiteral(t *testing.T) {
	conn, r := dialIMAPWire(t, nil)
	sendIMAP(t, conn, r, "a1 LOGIN u p\r\n", "a1")
	sendIMAP(t, conn, r, "a2 SELECT INBOX\r\n", "a2")
	if resp := sendIMAP(t, conn, r, "a3 SEARCH\r\n", "a3"); !strings.HasPrefix(resp, "* SEARCH 1 2 3\r\n") {
		t.Errorf("empty SEARCH = %q, want every message", resp)
	}

	word := "pizza" // sent as a literal
	if _, err := fmt.Fprintf(conn, "a4 SEARCH CHARSET UTF-8 BODY {%d}\r\n", len(word)); err != nil {
		t.Fatal(err)
	}
	if cont, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(cont, "+ ") {
		t.Fatalf("continuation = %q, %v; want a + continuation request", cont, err)
	}
	if resp := sendIMAP(t, conn, r, word+" SUBJECT {5+}\r\nlunch\r\n", "a4"); !strings.HasPrefix(resp, "* SEARCH 2\r\n") {
		t.Errorf("SEARCH with literals = %q, want * SEARCH 2", resp)
	}
}

// TestIMAP_Wire_OverlongCommandClosed checks a command line over the limit
// is refused with BYE and its connection closed, while the server keeps
// serving others.
func TestIMAP_Wire_OverlongCommandClosed(t *testing.T) {
	port := freePort(t)
	srv := imapserver.New(&config.IMAPConfig{Enabled: true, Port: port, Mailboxes: wireMailboxes()}, scenarios.New(nil), logger.New(100))
	startServer(t, srv)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	dial := func() (net.Conn, *bufio.Reader) {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		r := bufio.NewReader(conn)
		_, _ = r.ReadString('\n')
		return conn, r
	}

	conn, r := dial()
	go func() {
		_, _ = conn.Write([]byte("a1 SEARCH " + strings.Repeat("(", 20<<20) + "\r\n"))
	}()
	if line, err := r.ReadString('\n'); err != nil || !strings.HasPrefix(line, "* BYE") {
		t.Fatalf("overlong command -> %q, %v; want * BYE", line, err)
	}

	other, otherR := dial()
	if resp := sendIMAP(t, other, otherR, "b1 NOOP\r\n", "b1"); !strings.HasPrefix(tagged(resp, "b1"), "b1 OK") {
		t.Fatalf("server stopped serving after the overlong command: %q", resp)
	}
}
