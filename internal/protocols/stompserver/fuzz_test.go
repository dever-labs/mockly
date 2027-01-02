package stompserver

import (
	"bufio"
	"strings"
	"testing"
)

// FuzzReadSTOMPFrame checks no byte stream can panic the frame parser.
func FuzzReadSTOMPFrame(f *testing.F) {
	for _, seed := range []string{
		"CONNECT\naccept-version:1.2\n\n\x00",
		"SEND\ndestination:/q\ncontent-length:3\n\nabc\x00",
		"SEND\ncontent-length:-1\n\n\x00", "SEND\ncontent-length:99\n\nab\x00", "\n\n\nSUBSCRIBE\nid:1\n\n\x00",
		"MESSAGE\r\nk:v\r\nk:w\r\n\r\nbody\x00", "NOCOLON\nheader\n\n\x00",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		r := bufio.NewReader(strings.NewReader(input))
		for i := 0; i < 16; i++ {
			if _, _, _, err := readSTOMPFrame(r); err != nil {
				return
			}
		}
	})
}
