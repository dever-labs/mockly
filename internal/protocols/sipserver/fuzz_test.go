package sipserver

import (
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// FuzzParseSIPMessage checks no datagram can panic the message parser or
// the response it builds.
func FuzzParseSIPMessage(f *testing.F) {
	for _, seed := range []string{
		"INVITE sip:a@b SIP/2.0\r\nVia: SIP/2.0/UDP h;branch=z9\r\nv: x, y\r\nCall-ID: 1\r\nl: 2\r\n\r\nhi",
		"ACK sip:a@b SIP/2.0\r\n\r\n", "X\r\n\r\n", "", ":\r\n\r\n", "REGISTER sip:g/users/bob SIP/2.0\r\nContent-Length: -5\r\n\r\n",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		method, uri, headers, vias, _ := parseSIPMessage([]byte(input))
		if method == "" {
			return
		}
		_ = buildSIPResponse(config.SIPResponse{Status: 200, Reason: "OK"}, headers, vias)
		_, _ = matchSIPURI("sip:g/users/{user}", uri)
		_, _ = matchSIPURI("sip:*@b", uri)
	})
}
