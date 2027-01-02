package sipserver_test

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/sipserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

func startSIPWire(t *testing.T, mocks []config.SIPMock) net.Conn {
	t.Helper()
	port := freeUDPPort(t)
	srv := sipserver.New(&config.SIPConfig{Enabled: true, Port: port, Mocks: mocks}, state.New(), scenarios.New(nil), logger.New(100))
	startServer(t, srv)
	conn, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("dial SIP: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func sipRequest(method, uri, callID string, extra ...string) string {
	return method + " " + uri + " SIP/2.0\r\n" +
		"Via: SIP/2.0/UDP 127.0.0.1:5070;branch=z9hG4bK" + callID + "\r\n" +
		"From: <sip:bob@example.com>;tag=b1\r\n" +
		"To: <sip:alice@example.com>\r\n" +
		"Call-ID: " + callID + "\r\n" +
		"CSeq: 1 " + method + "\r\n" +
		strings.Join(extra, "") +
		"Content-Length: 0\r\n\r\n"
}

func sipExchange(t *testing.T, conn net.Conn, req string) string {
	t.Helper()
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write SIP request: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read SIP response: %v", err)
	}
	return string(buf[:n])
}

// sipHeaderLines returns the values of every header line named name.
func sipHeaderLines(resp, name string) []string {
	var out []string
	for _, line := range strings.Split(strings.SplitN(resp, "\r\n\r\n", 2)[0], "\r\n")[1:] {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(k, name) {
			out = append(out, strings.TrimSpace(v))
		}
	}
	return out
}

// TestSIP_Wire_TemplatedURIParam checks a {name} capture in a path-style
// URI pattern is rendered into the response body and headers — the docs'
// sip:gateway.example.com/users/{user} example.
func TestSIP_Wire_TemplatedURIParam(t *testing.T) {
	conn := startSIPWire(t, []config.SIPMock{{
		ID:     "user",
		Method: "REGISTER",
		URI:    "sip:gateway.example.com/users/{user}",
		Response: config.SIPResponse{
			Status:  200,
			Headers: map[string]string{"X-User": "{{.request.params.user}}"},
			Body:    "registered {{.request.params.user}}",
		},
	}})
	resp := sipExchange(t, conn, sipRequest("REGISTER", "sip:gateway.example.com/users/alice", "c1"))
	if !strings.HasPrefix(resp, "SIP/2.0 200 OK\r\n") {
		t.Fatalf("response = %q, want 200 OK", resp)
	}
	if !strings.HasSuffix(resp, "\r\n\r\nregistered alice") {
		t.Errorf("body not rendered from the capture: %q", resp)
	}
	if got := sipHeaderLines(resp, "X-User"); len(got) != 1 || got[0] != "alice" {
		t.Errorf("X-User = %v, want [alice]", got)
	}
}

// TestSIP_Wire_ACKGetsNoResponse checks ACK is never answered (RFC 3261
// 17.2.1: ACK has no response), while the next request still is.
func TestSIP_Wire_ACKGetsNoResponse(t *testing.T) {
	conn := startSIPWire(t, []config.SIPMock{{ID: "any", Method: "*", Response: config.SIPResponse{Status: 200}}})
	if _, err := conn.Write([]byte(sipRequest("ACK", "sip:alice@example.com", "ack-1"))); err != nil {
		t.Fatal(err)
	}
	// Datagrams from one server socket arrive in order, so if the ACK had
	// been answered that answer would be read first.
	resp := sipExchange(t, conn, sipRequest("OPTIONS", "sip:alice@example.com", "opt-1"))
	if got := sipHeaderLines(resp, "CSeq"); len(got) != 1 || got[0] != "1 OPTIONS" {
		t.Fatalf("first response after ACK has CSeq %v, want the OPTIONS answer (ACK was answered)", got)
	}
}

// TestSIP_Wire_DialogHeaders checks the response copies every Via in order,
// reads compact and differently-cased header names, and adds a To tag.
func TestSIP_Wire_DialogHeaders(t *testing.T) {
	conn := startSIPWire(t, []config.SIPMock{{ID: "inv", Method: "INVITE", Response: config.SIPResponse{Status: 180}}})
	req := "INVITE sip:alice@example.com SIP/2.0\r\n" +
		"v: SIP/2.0/UDP proxy.example.com;branch=z9hG4bKp1\r\n" +
		"Via: SIP/2.0/UDP 127.0.0.1:5070;branch=z9hG4bKc1, SIP/2.0/UDP 10.0.0.1;branch=z9hG4bKc0\r\n" +
		"f: <sip:bob@example.com>;tag=b1\r\n" +
		"t: <sip:alice@example.com>\r\n" +
		"call-id: dlg-1\r\n" +
		"cseq: 7 INVITE\r\n" +
		"l: 0\r\n\r\n"
	resp := sipExchange(t, conn, req)

	wantVia := []string{
		"SIP/2.0/UDP proxy.example.com;branch=z9hG4bKp1",
		"SIP/2.0/UDP 127.0.0.1:5070;branch=z9hG4bKc1",
		"SIP/2.0/UDP 10.0.0.1;branch=z9hG4bKc0",
	}
	if got := sipHeaderLines(resp, "Via"); strings.Join(got, "|") != strings.Join(wantVia, "|") {
		t.Errorf("Via = %q, want %q", got, wantVia)
	}
	if got := sipHeaderLines(resp, "From"); len(got) != 1 || got[0] != "<sip:bob@example.com>;tag=b1" {
		t.Errorf("From = %v", got)
	}
	if got := sipHeaderLines(resp, "Call-ID"); len(got) != 1 || got[0] != "dlg-1" {
		t.Errorf("Call-ID = %v, want [dlg-1]", got)
	}
	if got := sipHeaderLines(resp, "CSeq"); len(got) != 1 || got[0] != "7 INVITE" {
		t.Errorf("CSeq = %v, want [7 INVITE]", got)
	}
	to := sipHeaderLines(resp, "To")
	if len(to) != 1 || !strings.HasPrefix(to[0], "<sip:alice@example.com>;tag=") {
		t.Fatalf("To = %v, want the request's To with a tag", to)
	}
	// A retransmission gets the same tag.
	if again := sipHeaderLines(sipExchange(t, conn, req), "To"); len(again) != 1 || again[0] != to[0] {
		t.Errorf("retransmitted INVITE got To %v, want %v", again, to)
	}
}
