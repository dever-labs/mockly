package stompserver_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/stompserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

type stompFrame struct {
	command string
	headers map[string]string
	body    string
}

// readFrame reads one frame, honouring content-length like a real client.
func readFrame(t *testing.T, r *bufio.Reader) stompFrame {
	t.Helper()
	f := stompFrame{headers: map[string]string{}}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read STOMP frame: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if f.command == "" {
			if line != "" { // heart-beat EOLs before a frame
				f.command = line
			}
			continue
		}
		if line == "" {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok {
			if _, seen := f.headers[k]; !seen {
				f.headers[k] = v
			}
		}
	}
	if cl, ok := f.headers["content-length"]; ok {
		n, err := strconv.Atoi(cl)
		if err != nil {
			t.Fatalf("bad content-length %q", cl)
		}
		buf := make([]byte, n+1)
		if _, err := io.ReadFull(r, buf); err != nil {
			t.Fatalf("read STOMP body: %v", err)
		}
		if buf[n] != 0 {
			t.Fatalf("frame body not NUL-terminated after content-length %d", n)
		}
		f.body = string(buf[:n])
		return f
	}
	body, err := r.ReadString(0)
	if err != nil {
		t.Fatalf("read STOMP body: %v", err)
	}
	f.body = strings.TrimSuffix(body, "\x00")
	return f
}

func sendFrame(t *testing.T, conn net.Conn, command string, headers []string, body string) {
	t.Helper()
	raw := command + "\n" + strings.Join(headers, "\n")
	if len(headers) > 0 {
		raw += "\n"
	}
	raw += "\n" + body + "\x00"
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatalf("write %s: %v", command, err)
	}
}

// expectReceipt reads the next frame and checks it is the RECEIPT for id.
func expectReceipt(t *testing.T, r *bufio.Reader, id string) {
	t.Helper()
	f := readFrame(t, r)
	if f.command != "RECEIPT" || f.headers["receipt-id"] != id {
		t.Fatalf("got %s %v, want RECEIPT for %s", f.command, f.headers, id)
	}
}

func startSTOMPWire(t *testing.T, mocks []config.STOMPMock) (*stompserver.Server, string) {
	t.Helper()
	port := freePort(t)
	srv := stompserver.New(&config.STOMPConfig{Enabled: true, Port: port, Mocks: mocks}, state.New(), scenarios.New(nil), logger.New(100))
	startServer(t, srv)
	return srv, fmt.Sprintf("127.0.0.1:%d", port)
}

// TestSTOMP_Wire_ResponseContentTypeHeadersAndDestination checks a mock's
// response is delivered to response.destination with its content_type,
// extra headers, a templated body and a content-length; and that SEND and
// SUBSCRIBE are answered with a RECEIPT when they ask for one.
func TestSTOMP_Wire_ResponseContentTypeHeadersAndDestination(t *testing.T) {
	_, addr := startSTOMPWire(t, []config.STOMPMock{{
		ID:          "process-order",
		Destination: "/queue/orders",
		Response: &config.STOMPResponse{
			Destination: "/topic/order-events",
			Body:        `{"status":"queued","order":{{.body}}}`,
			ContentType: "application/json",
			Headers:     map[string]string{"x-source": "mockly"},
		},
	}})

	sub, subR := dialSTOMP(t, addr)
	defer sub.Close() //nolint:errcheck
	sendFrame(t, sub, "SUBSCRIBE", []string{"id:s1", "destination:/topic/order-events", "receipt:sub-1"}, "")
	expectReceipt(t, subR, "sub-1")

	pub, pubR := dialSTOMP(t, addr)
	defer pub.Close() //nolint:errcheck
	sendFrame(t, pub, "SEND", []string{"destination:/queue/orders", "receipt:send-1"}, "42")
	expectReceipt(t, pubR, "send-1")

	msg := readFrame(t, subR)
	if msg.command != "MESSAGE" {
		t.Fatalf("got %s, want MESSAGE", msg.command)
	}
	if got := msg.headers["destination"]; got != "/topic/order-events" {
		t.Errorf("destination = %q, want /topic/order-events", got)
	}
	if got := msg.headers["subscription"]; got != "s1" {
		t.Errorf("subscription = %q, want s1", got)
	}
	if got := msg.headers["content-type"]; got != "application/json" {
		t.Errorf("content-type = %q, want application/json", got)
	}
	if got := msg.headers["x-source"]; got != "mockly" {
		t.Errorf("x-source = %q, want mockly", got)
	}
	if want := `{"status":"queued","order":42}`; msg.body != want {
		t.Errorf("body = %q, want %q", msg.body, want)
	}
	if got := msg.headers["content-length"]; got != strconv.Itoa(len(msg.body)) {
		t.Errorf("content-length = %q, want %d", got, len(msg.body))
	}
}

// TestSTOMP_Wire_Unsubscribe checks UNSUBSCRIBE stops delivery for that
// subscription only.
func TestSTOMP_Wire_Unsubscribe(t *testing.T) {
	_, addr := startSTOMPWire(t, []config.STOMPMock{{ID: "echo", Destination: "*", Response: &config.STOMPResponse{Body: "echo"}}})

	sub, subR := dialSTOMP(t, addr)
	defer sub.Close() //nolint:errcheck
	sendFrame(t, sub, "SUBSCRIBE", []string{"id:a", "destination:/queue/a"}, "")
	sendFrame(t, sub, "SUBSCRIBE", []string{"id:b", "destination:/queue/b"}, "")
	sendFrame(t, sub, "UNSUBSCRIBE", []string{"id:a", "receipt:unsub-a"}, "")
	expectReceipt(t, subR, "unsub-a")

	pub, pubR := dialSTOMP(t, addr)
	defer pub.Close() //nolint:errcheck
	sendFrame(t, pub, "SEND", []string{"destination:/queue/a", "receipt:to-a"}, "x")
	expectReceipt(t, pubR, "to-a")
	sendFrame(t, pub, "SEND", []string{"destination:/queue/b"}, "y")

	// Delivery happens while the SEND is handled, so had /queue/a still been
	// subscribed its MESSAGE would arrive first.
	msg := readFrame(t, subR)
	if msg.command != "MESSAGE" || msg.headers["subscription"] != "b" || msg.headers["destination"] != "/queue/b" {
		t.Fatalf("first frame = %s %v, want the MESSAGE for subscription b", msg.command, msg.headers)
	}
}

// TestSTOMP_Wire_RepeatedHeaderFirstWins checks a repeated header keeps its
// first value (STOMP 1.2).
func TestSTOMP_Wire_RepeatedHeaderFirstWins(t *testing.T) {
	srv, addr := startSTOMPWire(t, nil)
	conn, r := dialSTOMP(t, addr)
	defer conn.Close() //nolint:errcheck
	sendFrame(t, conn, "SEND", []string{"destination:/queue/first", "destination:/queue/second", "receipt:r"}, "m")
	expectReceipt(t, r, "r")

	deadline := time.Now().Add(2 * time.Second)
	for len(srv.GetMessageStore().All()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	msgs := srv.GetMessageStore().All()
	if len(msgs) != 1 || msgs[0].Destination != "/queue/first" {
		t.Fatalf("captured %+v, want one message to /queue/first", msgs)
	}
}
