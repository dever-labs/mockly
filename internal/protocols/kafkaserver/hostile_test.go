package kafkaserver_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/kafkaserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

func startKafkaMocks(t *testing.T, mocks []config.KafkaMock) string {
	t.Helper()
	port := freePort(t)
	srv := kafkaserver.New(&config.KafkaConfig{Enabled: true, Port: port, Mocks: mocks}, state.New(), scenarios.New(nil), logger.New(100))
	startServer(t, srv)
	return fmt.Sprintf("127.0.0.1:%d", port)
}

func dialKafka(t *testing.T, addr string) net.Conn {
	t.Helper()
	var conn net.Conn
	var err error
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if conn, err = net.DialTimeout("tcp", addr, time.Second); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatalf("dial Kafka: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	return conn
}

// metadataTopicNames decodes a Metadata v0 response's topic names.
func metadataTopicNames(t *testing.T, r *bytes.Reader) []string {
	t.Helper()
	var brokers int32
	_ = binary.Read(r, binary.BigEndian, &brokers)
	for i := int32(0); i < brokers; i++ {
		var node, port int32
		_ = binary.Read(r, binary.BigEndian, &node)
		readTestKafkaString(t, r)
		_ = binary.Read(r, binary.BigEndian, &port)
	}
	var n int32
	_ = binary.Read(r, binary.BigEndian, &n)
	var names []string
	for i := int32(0); i < n; i++ {
		var topicErr int16
		_ = binary.Read(r, binary.BigEndian, &topicErr)
		names = append(names, readTestKafkaString(t, r))
		var partitions int32
		_ = binary.Read(r, binary.BigEndian, &partitions)
		for j := int32(0); j < partitions; j++ {
			var perr int16
			var id, leader, nrep, rep, nisr, isr int32
			_ = binary.Read(r, binary.BigEndian, &perr)
			for _, v := range []*int32{&id, &leader, &nrep, &rep, &nisr, &isr} {
				_ = binary.Read(r, binary.BigEndian, v)
			}
		}
	}
	return names
}

// TestKafka_Metadata_AllTopics checks a null (-1, v1+) or empty (v0) topic
// array, both "every topic", lists the mocks' literal topics instead of
// crashing the server (a -1 used to panic in makeslice).
func TestKafka_Metadata_AllTopics(t *testing.T) {
	addr := startKafkaMocks(t, []config.KafkaMock{{ID: "o", Topic: "orders"}, {ID: "p", Topic: "payments"}, {ID: "w", Topic: "logs-*"}})
	for _, count := range []int32{-1, 0} {
		conn := dialKafka(t, addr)
		body := new(bytes.Buffer)
		_ = binary.Write(body, binary.BigEndian, count)
		names := metadataTopicNames(t, kafkaRoundTrip(t, conn, 3, 0, body.Bytes()))
		if fmt.Sprint(names) != "[orders payments]" {
			t.Errorf("Metadata with topic count %d listed %v, want [orders payments]", count, names)
		}
	}
}

// TestKafka_HostileArrayLengths checks array lengths that are negative or
// far larger than the request are clamped rather than allocated or looped
// over, and the connection keeps answering.
func TestKafka_HostileArrayLengths(t *testing.T) {
	addr := startKafkaMocks(t, []config.KafkaMock{{ID: "o", Topic: "orders", Records: []config.KafkaRecord{{Value: "v"}}}})
	conn := dialKafka(t, addr)

	huge := int32(0x7fffffff)
	for _, tc := range []struct {
		name   string
		apiKey int16
		body   func() []byte
	}{
		{"metadata huge", 3, func() []byte { return binary.BigEndian.AppendUint32(nil, uint32(huge)) }},
		{"produce -1 topics", 0, func() []byte {
			b := []byte{0, 1, 0, 0, 0, 100} // acks, timeout
			return binary.BigEndian.AppendUint32(b, 0xffffffff)
		}},
		{"produce huge partitions", 0, func() []byte {
			b := []byte{0, 1, 0, 0, 0, 100}
			b = binary.BigEndian.AppendUint32(b, 1)
			b = append(b, kafkaString("orders")...)
			return binary.BigEndian.AppendUint32(b, uint32(huge))
		}},
		{"fetch huge topics", 1, func() []byte {
			b := make([]byte, 12)
			return binary.BigEndian.AppendUint32(b, uint32(huge))
		}},
		{"list offsets -1", 2, func() []byte {
			b := make([]byte, 4)
			return binary.BigEndian.AppendUint32(b, 0xffffffff)
		}},
	} {
		kafkaRoundTrip(t, conn, tc.apiKey, 0, tc.body())
	}
	// Still serving: a normal fetch works on the same connection.
	_, hw, _ := readFetchPartition(t, kafkaRoundTrip(t, conn, 1, 0, fetchBody(0, "orders", 0)), 0)
	if hw != 1 {
		t.Fatalf("fetch after hostile requests: high watermark %d, want 1", hw)
	}
}

// TestKafka_FetchDelayOncePerRequest checks a mock's delay is waited once
// for a Fetch, not once per topic that names it.
func TestKafka_FetchDelayOncePerRequest(t *testing.T) {
	const delay = 150 * time.Millisecond
	addr := startKafkaMocks(t, []config.KafkaMock{{ID: "all", Topic: "*", Delay: config.Duration{Duration: delay}, Records: []config.KafkaRecord{{Value: "v"}}}})
	conn := dialKafka(t, addr)

	b := new(bytes.Buffer)
	_ = binary.Write(b, binary.BigEndian, int32(-1))
	_ = binary.Write(b, binary.BigEndian, int32(100))
	_ = binary.Write(b, binary.BigEndian, int32(1))
	_ = binary.Write(b, binary.BigEndian, int32(5))
	for i := 0; i < 5; i++ {
		b.Write(kafkaString(fmt.Sprintf("t%d", i)))
		_ = binary.Write(b, binary.BigEndian, int32(1))
		_ = binary.Write(b, binary.BigEndian, int32(0))
		_ = binary.Write(b, binary.BigEndian, int64(0))
		_ = binary.Write(b, binary.BigEndian, int32(1<<20))
	}
	start := time.Now()
	kafkaRoundTrip(t, conn, 1, 0, b.Bytes())
	elapsed := time.Since(start)
	if elapsed < delay {
		t.Errorf("fetch took %v, want at least the %v delay", elapsed, delay)
	}
	if elapsed >= 3*delay {
		t.Errorf("fetch of 5 topics took %v, want about one %v delay, not one per topic", elapsed, delay)
	}
}
