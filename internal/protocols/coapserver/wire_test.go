package coapserver_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/coapserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// coapOption appends one option with RFC 7252 delta/length encoding,
// including the 13/14 extended forms real clients use for long values.
func coapOption(out []byte, delta int, value []byte) []byte {
	nibble := func(v int) (int, []byte) {
		switch {
		case v < 13:
			return v, nil
		case v < 269:
			return 13, []byte{byte(v - 13)}
		default:
			ext := make([]byte, 2)
			binary.BigEndian.PutUint16(ext, uint16(v-269))
			return 14, ext
		}
	}
	d, dExt := nibble(delta)
	l, lExt := nibble(len(value))
	out = append(out, byte(d<<4|l))
	out = append(out, dExt...)
	out = append(out, lExt...)
	return append(out, value...)
}

// coapRequest builds a request of message type msgType (0 CON, 1 NON) for
// method code and path.
func coapRequest(msgType, code byte, path string, msgID uint16, token []byte) []byte {
	out := []byte{0x40 | msgType<<4 | byte(len(token)), code, 0, 0}
	binary.BigEndian.PutUint16(out[2:4], msgID)
	out = append(out, token...)
	last := 0
	for _, seg := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		out = coapOption(out, 11-last, []byte(seg))
		last = 11
	}
	return out
}

type coapReply struct {
	msgType, code byte
	msgID         uint16
	token         []byte
	contentFormat int // -1 when absent
	payload       string
}

func parseCoAPReply(t *testing.T, b []byte) coapReply {
	t.Helper()
	if len(b) < 4 || b[0]>>6 != 1 {
		t.Fatalf("not a CoAP v1 message: %x", b)
	}
	tkl := int(b[0] & 0x0f)
	r := coapReply{msgType: b[0] >> 4 & 0x03, code: b[1], msgID: binary.BigEndian.Uint16(b[2:4]), token: b[4 : 4+tkl], contentFormat: -1}
	rest := b[4+tkl:]
	last := 0
	for len(rest) > 0 {
		if rest[0] == 0xff {
			r.payload = string(rest[1:])
			break
		}
		delta, length := int(rest[0]>>4), int(rest[0]&0x0f)
		if delta >= 13 || length >= 13 {
			t.Fatalf("unexpected extended option in reply: %x", rest)
		}
		val := rest[1 : 1+length]
		rest = rest[1+length:]
		last += delta
		if last == 12 {
			cf := 0
			for _, v := range val {
				cf = cf<<8 | int(v)
			}
			r.contentFormat = cf
		}
	}
	return r
}

func startCoAPWire(t *testing.T, mocks []config.CoAPMock) string {
	t.Helper()
	port := freeUDPPort(t)
	srv := coapserver.New(&config.CoAPConfig{Enabled: true, Port: port, Mocks: mocks}, state.New(), scenarios.New(nil), logger.New(100))
	startServer(t, srv)
	return fmt.Sprintf("127.0.0.1:%d", port)
}

func coapRoundTrip(t *testing.T, addr string, req []byte) coapReply {
	t.Helper()
	conn, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatalf("dial CoAP: %v", err)
	}
	defer conn.Close() //nolint:errcheck
	buf := make([]byte, 2048)
	// UDP: retransmit like a real CoAP client until the server answers.
	for attempt := 0; attempt < 20; attempt++ {
		if _, err := conn.Write(req); err != nil {
			t.Fatalf("write CoAP request: %v", err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		n, err := conn.Read(buf)
		if err == nil {
			return parseCoAPReply(t, buf[:n])
		}
	}
	t.Fatal("no CoAP response")
	return coapReply{}
}

// TestCoAP_Wire_TemplatedParamAndContentFormat checks a {name} path capture
// is rendered into the payload and content_format is sent as the
// Content-Format option — the docs' region-sensor example.
func TestCoAP_Wire_TemplatedParamAndContentFormat(t *testing.T) {
	addr := startCoAPWire(t, []config.CoAPMock{
		{ID: "region-sensor", Method: "GET", Path: "/sensors/{type}", Response: config.CoAPResponse{
			Code: "2.05", Payload: "Reading for {{.request.params.type}}: 42", ContentFormat: 50,
		}},
	})
	token := []byte{0xde, 0xad}
	r := coapRoundTrip(t, addr, coapRequest(0, 0x01, "/sensors/humidity", 0x0102, token))
	if r.code != 0x45 {
		t.Errorf("code = %#x, want 2.05 (0x45)", r.code)
	}
	if r.payload != "Reading for humidity: 42" {
		t.Errorf("payload = %q, want %q", r.payload, "Reading for humidity: 42")
	}
	if r.contentFormat != 50 {
		t.Errorf("Content-Format = %d, want 50 (application/json)", r.contentFormat)
	}
	if r.msgType != 2 || r.msgID != 0x0102 || !bytes.Equal(r.token, token) {
		t.Errorf("reply type=%d id=%#x token=%x, want a piggybacked ACK echoing id 0x0102 and token dead", r.msgType, r.msgID, r.token)
	}
}

// TestCoAP_Wire_TwoByteContentFormat checks a content format above 255 is
// encoded in two bytes instead of being truncated to its low byte.
func TestCoAP_Wire_TwoByteContentFormat(t *testing.T) {
	addr := startCoAPWire(t, []config.CoAPMock{
		{ID: "cbor-ish", Method: "GET", Path: "/lwm2m", Response: config.CoAPResponse{Code: "2.05", Payload: "x", ContentFormat: 11542}},
	})
	r := coapRoundTrip(t, addr, coapRequest(0, 0x01, "/lwm2m", 1, nil))
	if r.contentFormat != 11542 {
		t.Errorf("Content-Format = %d, want 11542", r.contentFormat)
	}
}

// TestCoAP_Wire_LongPathSegment checks a Uri-Path segment of 13+ bytes
// (encoded with an extended option length) is parsed, not cut short.
func TestCoAP_Wire_LongPathSegment(t *testing.T) {
	addr := startCoAPWire(t, []config.CoAPMock{
		{ID: "long", Method: "GET", Path: "/sensors/{type}", Response: config.CoAPResponse{Code: "2.05", Payload: "{{.request.params.type}}"}},
	})
	long := "temperature-living-room-" + strings.Repeat("x", 300) // also needs the 2-byte form
	r := coapRoundTrip(t, addr, coapRequest(0, 0x01, "/sensors/"+long, 2, nil))
	if r.code != 0x45 || r.payload != long {
		t.Errorf("reply code=%#x payload=%q, want 2.05 with the long segment", r.code, r.payload)
	}
}

// TestCoAP_Wire_ResponseCodes checks any valid c.dd code is sent as is, not
// only the handful that used to be special-cased (everything else became
// 4.04).
func TestCoAP_Wire_ResponseCodes(t *testing.T) {
	for code, want := range map[string]byte{"2.03": 0x43, "4.01": 0x81, "4.03": 0x83, "4.05": 0x85, "5.03": 0xa3} {
		t.Run(code, func(t *testing.T) {
			addr := startCoAPWire(t, []config.CoAPMock{{ID: "c", Method: "GET", Path: "/c", Response: config.CoAPResponse{Code: code}}})
			if r := coapRoundTrip(t, addr, coapRequest(0, 0x01, "/c", 3, nil)); r.code != want {
				t.Errorf("code %s sent as %#x, want %#x", code, r.code, want)
			}
		})
	}
}

// TestCoAP_Wire_NonConfirmableGetsNonResponse checks a NON request is
// answered with a NON response rather than an ACK for a message that was
// never confirmable.
func TestCoAP_Wire_NonConfirmableGetsNonResponse(t *testing.T) {
	addr := startCoAPWire(t, []config.CoAPMock{{ID: "n", Method: "GET", Path: "/n", Response: config.CoAPResponse{Code: "2.05", Payload: "ok"}}})
	r := coapRoundTrip(t, addr, coapRequest(1, 0x01, "/n", 4, []byte{7}))
	if r.msgType != 1 {
		t.Errorf("response type = %d, want 1 (NON)", r.msgType)
	}
	if r.payload != "ok" || !bytes.Equal(r.token, []byte{7}) {
		t.Errorf("reply = %+v, want payload ok and token 07", r)
	}
}
