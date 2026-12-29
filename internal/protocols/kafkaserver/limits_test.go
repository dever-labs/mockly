package kafkaserver

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"net"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// requestHeader writes the api key/version, correlation id and client id
// that open every Kafka request (the size prefix is not included).
func requestHeader(apiKey int16, correlationID int32) *bytes.Buffer {
	b := new(bytes.Buffer)
	_ = binary.Write(b, binary.BigEndian, apiKey)
	_ = binary.Write(b, binary.BigEndian, int16(0))
	_ = binary.Write(b, binary.BigEndian, correlationID)
	writeKafkaString(b, "test")
	return b
}

func fetchRequest(correlationID int32, topics ...string) []byte {
	b := requestHeader(1, correlationID)
	_ = binary.Write(b, binary.BigEndian, int32(-1))  // replica id
	_ = binary.Write(b, binary.BigEndian, int32(100)) // max wait
	_ = binary.Write(b, binary.BigEndian, int32(1))   // min bytes
	_ = binary.Write(b, binary.BigEndian, int32(len(topics)))
	for _, topic := range topics {
		writeKafkaString(b, topic)
		_ = binary.Write(b, binary.BigEndian, int32(1)) // partitions
		_ = binary.Write(b, binary.BigEndian, int32(0)) // partition
		_ = binary.Write(b, binary.BigEndian, int64(0)) // fetch offset
		_ = binary.Write(b, binary.BigEndian, int32(1<<20))
	}
	return b.Bytes()
}

type fetchedRecord struct{ key, value string }

type fetchedTopic struct {
	topic     string
	errorCode int16
	records   []fetchedRecord
}

// parseFetchResponse decodes a framed v0 Fetch response, verifying each
// message's CRC.
func parseFetchResponse(t *testing.T, resp []byte) (int32, []fetchedTopic) {
	t.Helper()
	r := bytes.NewReader(resp)
	var size, correlationID, numTopics int32
	_ = binary.Read(r, binary.BigEndian, &size)
	if int(size) != len(resp)-4 {
		t.Fatalf("frame size = %d, want %d", size, len(resp)-4)
	}
	_ = binary.Read(r, binary.BigEndian, &correlationID)
	_ = binary.Read(r, binary.BigEndian, &numTopics)
	var out []fetchedTopic
	for i := int32(0); i < numTopics; i++ {
		ft := fetchedTopic{topic: readKafkaString(r)}
		var numPartitions, partition, setLen int32
		var highWater int64
		_ = binary.Read(r, binary.BigEndian, &numPartitions)
		_ = binary.Read(r, binary.BigEndian, &partition)
		_ = binary.Read(r, binary.BigEndian, &ft.errorCode)
		_ = binary.Read(r, binary.BigEndian, &highWater)
		_ = binary.Read(r, binary.BigEndian, &setLen)
		if numPartitions != 1 || partition != 0 {
			t.Fatalf("topic %q: partitions=%d partition=%d, want 1 and 0", ft.topic, numPartitions, partition)
		}
		set := make([]byte, setLen)
		if _, err := io.ReadFull(r, set); err != nil {
			t.Fatalf("read message set: %v", err)
		}
		sr := bytes.NewReader(set)
		for sr.Len() > 0 {
			var offset int64
			var msgSize int32
			var crc uint32
			_ = binary.Read(sr, binary.BigEndian, &offset)
			_ = binary.Read(sr, binary.BigEndian, &msgSize)
			_ = binary.Read(sr, binary.BigEndian, &crc)
			payload := make([]byte, msgSize-4)
			if _, err := io.ReadFull(sr, payload); err != nil {
				t.Fatalf("read message payload: %v", err)
			}
			if got := crc32.ChecksumIEEE(payload); got != crc {
				t.Fatalf("crc = %x, want %x", crc, got)
			}
			pr := bytes.NewReader(payload[2:]) // skip magic, attributes
			key := readKafkaBytes(pr)
			value := readKafkaBytes(pr)
			ft.records = append(ft.records, fetchedRecord{string(key), string(value)})
		}
		out = append(out, ft)
	}
	if r.Len() != 0 {
		t.Fatalf("%d trailing bytes in fetch response", r.Len())
	}
	return correlationID, out
}

func TestKafka_Fetch_ServesMockRecords(t *testing.T) {
	srv := newTestKafkaServer(t, []config.KafkaMock{{
		ID:      "orders",
		Topic:   "orders-*",
		Records: []config.KafkaRecord{{Key: "k1", Value: "v1"}, {Value: "v2"}},
	}})
	resp, err := srv.handleRequest(fetchRequest(42, "orders-new", "payments"))
	if err != nil {
		t.Fatal(err)
	}
	corr, topics := parseFetchResponse(t, resp)
	if corr != 42 {
		t.Errorf("correlation id = %d, want 42", corr)
	}
	if len(topics) != 2 {
		t.Fatalf("topics = %+v, want 2", topics)
	}
	got := topics[0]
	if got.topic != "orders-new" || got.errorCode != 0 {
		t.Errorf("first topic = %+v", got)
	}
	want := []fetchedRecord{{"k1", "v1"}, {"", "v2"}}
	if len(got.records) != len(want) || got.records[0] != want[0] || got.records[1] != want[1] {
		t.Errorf("records = %+v, want %+v", got.records, want)
	}
	if topics[1].topic != "payments" || topics[1].errorCode != 0 || len(topics[1].records) != 0 {
		t.Errorf("unmatched topic = %+v, want an empty set with no error", topics[1])
	}
}

func TestKafka_Fetch_FaultReturnsErrorCodeAndEmptySet(t *testing.T) {
	mocks := []config.KafkaMock{{ID: "m", Topic: "orders", Records: []config.KafkaRecord{{Value: "v"}}}}
	for _, tc := range []struct {
		name string
		code int16
		want int16
	}{
		{"default code", 0, 5},
		{"custom code", 7, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := scenarios.New(nil)
			srv := New(&config.KafkaConfig{Enabled: true, Mocks: mocks}, state.New(), sc, logger.New(10))
			sc.SetDirectFaults(config.ProtocolFaults{Kafka: &config.KafkaFault{ErrorCode: tc.code}})
			resp, err := srv.handleRequest(fetchRequest(1, "orders"))
			if err != nil {
				t.Fatal(err)
			}
			_, topics := parseFetchResponse(t, resp)
			if len(topics) != 1 || topics[0].errorCode != tc.want || len(topics[0].records) != 0 {
				t.Fatalf("topics = %+v, want error %d and no records", topics, tc.want)
			}
		})
	}
}

// TestKafka_HandleConn_RejectsOversizedFrame: a size prefix above the 10 MiB
// limit (or negative) closes the connection instead of allocating it.
func TestKafka_HandleConn_RejectsOversizedFrame(t *testing.T) {
	for _, size := range []int32{10*1024*1024 + 1, -1} {
		srv := newTestKafkaServer(t, nil)
		client, server := net.Pipe()
		t.Cleanup(func() { _ = client.Close() })
		done := make(chan struct{})
		go func() {
			srv.handleConn(server)
			close(done)
		}()
		_ = client.SetDeadline(time.Now().Add(5 * time.Second))
		if err := binary.Write(client, binary.BigEndian, size); err != nil {
			t.Fatalf("size %d: write prefix: %v", size, err)
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("size %d: handleConn did not return", size)
		}
		if _, err := client.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("size %d: read after oversize prefix = %v, want EOF", size, err)
		}
	}
}

// TestKafka_HandleConn_ServesFramesInOrder: frames at the limit's happy side
// are answered on the same connection, one after another.
func TestKafka_HandleConn_ServesFramesInOrder(t *testing.T) {
	srv := newTestKafkaServer(t, []config.KafkaMock{{ID: "m", Topic: "t", Records: []config.KafkaRecord{{Value: "v"}}}})
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	go srv.handleConn(server)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	for i := int32(1); i <= 2; i++ {
		req := fetchRequest(i, "t")
		frame := new(bytes.Buffer)
		_ = binary.Write(frame, binary.BigEndian, int32(len(req)))
		frame.Write(req)
		if _, err := client.Write(frame.Bytes()); err != nil {
			t.Fatal(err)
		}
		var size int32
		if err := binary.Read(client, binary.BigEndian, &size); err != nil {
			t.Fatal(err)
		}
		rest := make([]byte, size)
		if _, err := io.ReadFull(client, rest); err != nil {
			t.Fatal(err)
		}
		resp := append(binary.BigEndian.AppendUint32(nil, uint32(size)), rest...)
		corr, topics := parseFetchResponse(t, resp)
		if corr != i || len(topics) != 1 || len(topics[0].records) != 1 {
			t.Fatalf("frame %d: corr=%d topics=%+v", i, corr, topics)
		}
	}
}

// TestKafka_Produce_RejectsOversizedRecordSet: a record set length above the
// 10 MiB limit (or negative) is not allocated or stored; the reply carries
// no topic responses.
func TestKafka_Produce_RejectsOversizedRecordSet(t *testing.T) {
	for _, setLen := range []int32{10*1024*1024 + 1, -5} {
		srv := newTestKafkaServer(t, nil)
		b := requestHeader(0, 9)
		_ = binary.Write(b, binary.BigEndian, int16(1))    // acks
		_ = binary.Write(b, binary.BigEndian, int32(1000)) // timeout
		_ = binary.Write(b, binary.BigEndian, int32(1))    // topics
		writeKafkaString(b, "orders")
		_ = binary.Write(b, binary.BigEndian, int32(1)) // partitions
		_ = binary.Write(b, binary.BigEndian, int32(0)) // partition
		_ = binary.Write(b, binary.BigEndian, setLen)
		resp, err := srv.handleRequest(b.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		want := []byte{0, 0, 0, 4, 0, 0, 0, 9} // size 4, correlation id 9, empty body
		if !bytes.Equal(resp, want) {
			t.Errorf("record set %d: response = %v, want %v", setLen, resp, want)
		}
		if n := len(srv.GetMessageStore().All()); n != 0 {
			t.Errorf("record set %d: stored %d messages, want 0", setLen, n)
		}
	}
}
