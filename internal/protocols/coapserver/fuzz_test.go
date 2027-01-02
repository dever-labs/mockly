package coapserver

import (
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// FuzzParseCoAPPacket checks no datagram can panic the packet parser or
// the response it builds.
func FuzzParseCoAPPacket(f *testing.F) {
	f.Add([]byte{0x41, 0x01, 0x12, 0x34, 0x7a, 0xb4, 't', 'e', 'm', 'p'})
	f.Add([]byte{0x40, 0x01, 0, 1, 0xbd, 0x00, 'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j', 'k', 'l', 'm'})
	f.Add([]byte{0x40, 0x01, 0, 1, 0xde, 0x00, 0x01})
	f.Add([]byte{0x4f, 0x01, 0, 1})
	f.Add([]byte{0x40, 0x01, 0, 1, 0xff, 'p'})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, msgID, token, _ := parseCoAPPacket(data)
		_ = buildCoAPResponse(1, msgID, token, config.CoAPResponse{Code: "2.05", Payload: "x", ContentFormat: 11542})
	})
}
