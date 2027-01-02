package kafkaserver

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// FuzzHandleRequest checks no request body can panic the decoder.
func FuzzHandleRequest(f *testing.F) {
	header := func(apiKey, version int16) []byte {
		b := new(bytes.Buffer)
		_ = binary.Write(b, binary.BigEndian, apiKey)
		_ = binary.Write(b, binary.BigEndian, version)
		_ = binary.Write(b, binary.BigEndian, int32(1))
		writeKafkaString(b, "fuzz")
		return b.Bytes()
	}
	f.Add(header(18, 0))
	f.Add(append(header(3, 0), 0xff, 0xff, 0xff, 0xff))
	f.Add(append(header(3, 0), 0, 0, 0, 1, 0, 6, 'o', 'r', 'd', 'e', 'r', 's'))
	f.Add(append(header(0, 0), 0, 1, 0, 0, 0, 100, 0, 0, 0, 1, 0, 1, 'o', 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 30))
	f.Add(append(header(1, 4), make([]byte, 30)...))
	f.Add(append(header(2, 1), 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 1))
	srv := New(&config.KafkaConfig{Enabled: true, Port: 9092, Mocks: []config.KafkaMock{
		{ID: "o", Topic: "*", Records: []config.KafkaRecord{{Key: "k", Value: "v", Headers: map[string]string{"h": "x"}}}},
	}}, state.New(), scenarios.New(nil), logger.New(10))
	f.Fuzz(func(t *testing.T, req []byte) {
		_, _ = srv.handleRequest(req)
	})
}
