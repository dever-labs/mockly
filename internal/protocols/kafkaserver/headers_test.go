package kafkaserver_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/kafkaserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// startKafkaWithRecords starts a Kafka mock serving records on topic
// "orders" and returns a connection to it.
func startKafkaWithRecords(t *testing.T, records []config.KafkaRecord) net.Conn {
	t.Helper()
	port := freePort(t)
	srv := kafkaserver.New(&config.KafkaConfig{
		Enabled: true,
		Port:    port,
		Mocks:   []config.KafkaMock{{ID: "orders", Topic: "orders", Records: records}},
	}, state.New(), scenarios.New(nil), logger.New(100))
	startServer(t, srv)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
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

// kafkaRoundTrip sends one framed request (api key, version, correlation id
// 7, client id, body) and returns the response body after its correlation id.
func kafkaRoundTrip(t *testing.T, conn net.Conn, apiKey, apiVersion int16, body []byte) *bytes.Reader {
	t.Helper()
	req := new(bytes.Buffer)
	_ = binary.Write(req, binary.BigEndian, apiKey)
	_ = binary.Write(req, binary.BigEndian, apiVersion)
	_ = binary.Write(req, binary.BigEndian, int32(7))
	req.Write(kafkaString("headers-test"))
	req.Write(body)
	frame := new(bytes.Buffer)
	_ = binary.Write(frame, binary.BigEndian, int32(req.Len()))
	frame.Write(req.Bytes())
	if _, err := conn.Write(frame.Bytes()); err != nil {
		t.Fatalf("write Kafka request: %v", err)
	}
	var size int32
	if err := binary.Read(conn, binary.BigEndian, &size); err != nil {
		t.Fatalf("read Kafka response size: %v", err)
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(conn, payload); err != nil {
		t.Fatalf("read Kafka response: %v", err)
	}
	r := bytes.NewReader(payload)
	var corr int32
	_ = binary.Read(r, binary.BigEndian, &corr)
	if corr != 7 {
		t.Fatalf("correlation id = %d, want 7", corr)
	}
	return r
}

// fetchBody encodes a Fetch request body of the given version for partition
// 0 of topic, starting at fetchOffset.
func fetchBody(version int16, topic string, fetchOffset int64) []byte {
	b := new(bytes.Buffer)
	_ = binary.Write(b, binary.BigEndian, int32(-1))  // replica id
	_ = binary.Write(b, binary.BigEndian, int32(100)) // max wait
	_ = binary.Write(b, binary.BigEndian, int32(1))   // min bytes
	if version >= 3 {
		_ = binary.Write(b, binary.BigEndian, int32(1<<20)) // max bytes
	}
	if version >= 4 {
		b.WriteByte(0) // isolation level: read uncommitted
	}
	_ = binary.Write(b, binary.BigEndian, int32(1))
	b.Write(kafkaString(topic))
	_ = binary.Write(b, binary.BigEndian, int32(1)) // partitions
	_ = binary.Write(b, binary.BigEndian, int32(0)) // partition
	_ = binary.Write(b, binary.BigEndian, fetchOffset)
	_ = binary.Write(b, binary.BigEndian, int32(1<<20))
	return b.Bytes()
}

type batchRecord struct {
	offset  int64
	key     *string
	value   string
	headers map[string]string
}

func readVarint(t *testing.T, r *bytes.Reader) int64 {
	t.Helper()
	v, err := binary.ReadVarint(r)
	if err != nil {
		t.Fatalf("read varint: %v", err)
	}
	return v
}

func readVarintString(t *testing.T, r *bytes.Reader) *string {
	t.Helper()
	n := readVarint(t, r)
	if n < 0 {
		return nil
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatalf("read varint bytes: %v", err)
	}
	s := string(buf)
	return &s
}

// decodeRecordBatches decodes a Fetch v4 records field: RecordBatches
// (magic 2), verifying each batch's length and CRC-32C.
func decodeRecordBatches(t *testing.T, set []byte) []batchRecord {
	t.Helper()
	var out []batchRecord
	r := bytes.NewReader(set)
	for r.Len() > 0 {
		var baseOffset int64
		var batchLen, leaderEpoch int32
		_ = binary.Read(r, binary.BigEndian, &baseOffset)
		_ = binary.Read(r, binary.BigEndian, &batchLen)
		batch := make([]byte, batchLen)
		if _, err := io.ReadFull(r, batch); err != nil {
			t.Fatalf("batch length %d overruns the record set: %v", batchLen, err)
		}
		br := bytes.NewReader(batch)
		_ = binary.Read(br, binary.BigEndian, &leaderEpoch)
		magic, _ := br.ReadByte()
		if magic != 2 {
			t.Fatalf("magic = %d, want 2", magic)
		}
		var crc uint32
		_ = binary.Read(br, binary.BigEndian, &crc)
		covered := batch[len(batch)-br.Len():]
		if got := crc32.Checksum(covered, crc32.MakeTable(crc32.Castagnoli)); got != crc {
			t.Fatalf("batch crc = %08x, computed CRC-32C %08x", crc, got)
		}
		var attrs int16
		var lastOffsetDelta, baseSequence, count int32
		var baseTS, maxTS, producerID int64
		var producerEpoch int16
		for _, f := range []any{&attrs, &lastOffsetDelta, &baseTS, &maxTS, &producerID, &producerEpoch, &baseSequence, &count} {
			_ = binary.Read(br, binary.BigEndian, f)
		}
		if attrs != 0 {
			t.Fatalf("batch attributes = %d, want 0 (uncompressed)", attrs)
		}
		if lastOffsetDelta != count-1 {
			t.Fatalf("last offset delta = %d, want %d", lastOffsetDelta, count-1)
		}
		for i := int32(0); i < count; i++ {
			recLen := readVarint(t, br)
			before := br.Len()
			_, _ = br.ReadByte() // attributes
			readVarint(t, br)    // timestamp delta
			rec := batchRecord{offset: baseOffset + readVarint(t, br), headers: map[string]string{}}
			rec.key = readVarintString(t, br)
			if v := readVarintString(t, br); v != nil {
				rec.value = *v
			}
			for n := readVarint(t, br); n > 0; n-- {
				k := readVarintString(t, br)
				v := readVarintString(t, br)
				rec.headers[*k] = *v
			}
			if consumed := int64(before - br.Len()); consumed != recLen {
				t.Fatalf("record length = %d, consumed %d", recLen, consumed)
			}
			out = append(out, rec)
		}
		if br.Len() != 0 {
			t.Fatalf("%d trailing bytes in batch", br.Len())
		}
	}
	return out
}

// readFetchPartition reads a single-topic, single-partition Fetch response
// of the given version and returns its error code, high watermark and
// records bytes.
func readFetchPartition(t *testing.T, r *bytes.Reader, version int16) (int16, int64, []byte) {
	t.Helper()
	if version >= 1 {
		var throttle int32
		_ = binary.Read(r, binary.BigEndian, &throttle)
	}
	var numTopics, numPartitions, partition int32
	_ = binary.Read(r, binary.BigEndian, &numTopics)
	var topicLen int16
	_ = binary.Read(r, binary.BigEndian, &topicLen)
	_, _ = r.Seek(int64(topicLen), io.SeekCurrent)
	_ = binary.Read(r, binary.BigEndian, &numPartitions)
	_ = binary.Read(r, binary.BigEndian, &partition)
	if numTopics != 1 || numPartitions != 1 || partition != 0 {
		t.Fatalf("topics=%d partitions=%d partition=%d, want 1, 1, 0", numTopics, numPartitions, partition)
	}
	var errorCode int16
	var highWatermark int64
	_ = binary.Read(r, binary.BigEndian, &errorCode)
	_ = binary.Read(r, binary.BigEndian, &highWatermark)
	if version >= 4 {
		var lastStable int64
		var aborted int32
		_ = binary.Read(r, binary.BigEndian, &lastStable)
		_ = binary.Read(r, binary.BigEndian, &aborted)
		if lastStable != highWatermark || aborted != 0 {
			t.Fatalf("last stable offset = %d, aborted transactions = %d; want %d and 0", lastStable, aborted, highWatermark)
		}
	}
	var setLen int32
	_ = binary.Read(r, binary.BigEndian, &setLen)
	set := make([]byte, setLen)
	if _, err := io.ReadFull(r, set); err != nil {
		t.Fatalf("read records: %v", err)
	}
	if r.Len() != 0 {
		t.Fatalf("%d trailing bytes in fetch response", r.Len())
	}
	return errorCode, highWatermark, set
}

func TestKafka_ApiVersions_AdvertisesFetchV4(t *testing.T) {
	conn := startKafkaWithRecords(t, nil)
	r := kafkaRoundTrip(t, conn, 18, 0, nil)
	var errorCode int16
	var n int32
	_ = binary.Read(r, binary.BigEndian, &errorCode)
	_ = binary.Read(r, binary.BigEndian, &n)
	if errorCode != 0 {
		t.Fatalf("ApiVersions v0 error code = %d, want 0", errorCode)
	}
	maxVersions := map[int16]int16{}
	for i := int32(0); i < n; i++ {
		var key, minV, maxV int16
		_ = binary.Read(r, binary.BigEndian, &key)
		_ = binary.Read(r, binary.BigEndian, &minV)
		_ = binary.Read(r, binary.BigEndian, &maxV)
		maxVersions[key] = maxV
	}
	if maxVersions[1] != 4 {
		t.Fatalf("Fetch max version = %d, want 4 (the first with record headers)", maxVersions[1])
	}
	if maxVersions[2] != 1 {
		t.Fatalf("ListOffsets max version = %d, want 1", maxVersions[2])
	}
}

// A real client opens with the newest ApiVersions it knows; a broker that
// only serves v0 answers UNSUPPORTED_VERSION in the v0 format so the client
// can downgrade, rather than a success the client would misparse.
func TestKafka_ApiVersions_NewerVersionGetsUnsupportedVersion(t *testing.T) {
	conn := startKafkaWithRecords(t, nil)
	r := kafkaRoundTrip(t, conn, 18, 3, nil)
	var errorCode int16
	var n int32
	_ = binary.Read(r, binary.BigEndian, &errorCode)
	_ = binary.Read(r, binary.BigEndian, &n)
	if errorCode != 35 {
		t.Fatalf("ApiVersions v3 error code = %d, want 35 (UNSUPPORTED_VERSION)", errorCode)
	}
	if n != 5 {
		t.Fatalf("ApiVersions v3 listed %d APIs, want the 5 supported ones", n)
	}
}

func TestKafka_FetchV4_SendsRecordHeaders(t *testing.T) {
	conn := startKafkaWithRecords(t, []config.KafkaRecord{
		{Key: "order-1", Value: `{"id":1}`, Headers: map[string]string{"trace-id": "abc", "content-type": "application/json"}},
		{Value: `{"id":2}`},
	})
	errorCode, hw, set := readFetchPartition(t, kafkaRoundTrip(t, conn, 1, 4, fetchBody(4, "orders", 0)), 4)
	if errorCode != 0 || hw != 2 {
		t.Fatalf("error code = %d, high watermark = %d; want 0 and 2", errorCode, hw)
	}
	recs := decodeRecordBatches(t, set)
	if len(recs) != 2 {
		t.Fatalf("got %d records, want 2", len(recs))
	}
	first, second := recs[0], recs[1]
	if first.offset != 0 || first.key == nil || *first.key != "order-1" || first.value != `{"id":1}` {
		t.Errorf("first record = offset %d key %v value %q", first.offset, first.key, first.value)
	}
	if len(first.headers) != 2 || first.headers["trace-id"] != "abc" || first.headers["content-type"] != "application/json" {
		t.Errorf("first record headers = %v", first.headers)
	}
	if second.offset != 1 || second.key != nil || second.value != `{"id":2}` || len(second.headers) != 0 {
		t.Errorf("second record = offset %d key %v value %q headers %v; want offset 1, null key, no headers", second.offset, second.key, second.value, second.headers)
	}
}

// A consumer that has read every record asks again from the high watermark;
// it must get nothing new rather than the same records forever.
func TestKafka_FetchV4_RespectsFetchOffset(t *testing.T) {
	conn := startKafkaWithRecords(t, []config.KafkaRecord{{Value: "a"}, {Value: "b"}, {Value: "c"}})
	_, hw, set := readFetchPartition(t, kafkaRoundTrip(t, conn, 1, 4, fetchBody(4, "orders", 2)), 4)
	recs := decodeRecordBatches(t, set)
	if hw != 3 || len(recs) != 1 || recs[0].offset != 2 || recs[0].value != "c" {
		t.Fatalf("fetch from offset 2: high watermark %d, records %+v; want 3 and only offset 2 (c)", hw, recs)
	}
	_, _, set = readFetchPartition(t, kafkaRoundTrip(t, conn, 1, 4, fetchBody(4, "orders", 3)), 4)
	if len(set) != 0 {
		t.Fatalf("fetch at the high watermark returned %d bytes of records, want none", len(set))
	}
}

// Fetch v0-v3 still get a v0 MessageSet (which has no headers), each with
// the fields of its version.
func TestKafka_FetchOlderVersions_StillServeMessageSet(t *testing.T) {
	conn := startKafkaWithRecords(t, []config.KafkaRecord{{Key: "k", Value: "v", Headers: map[string]string{"h": "x"}}, {Value: "w"}})
	for _, version := range []int16{0, 1, 3} {
		errorCode, hw, set := readFetchPartition(t, kafkaRoundTrip(t, conn, 1, version, fetchBody(version, "orders", 1)), version)
		if errorCode != 0 || hw != 2 {
			t.Fatalf("v%d: error code %d, high watermark %d; want 0 and 2", version, errorCode, hw)
		}
		r := bytes.NewReader(set)
		var offset int64
		var size int32
		var crc uint32
		_ = binary.Read(r, binary.BigEndian, &offset)
		_ = binary.Read(r, binary.BigEndian, &size)
		_ = binary.Read(r, binary.BigEndian, &crc)
		payload := make([]byte, size-4)
		if _, err := io.ReadFull(r, payload); err != nil {
			t.Fatalf("v%d: read message: %v", version, err)
		}
		if crc32.ChecksumIEEE(payload) != crc || payload[0] != 0 {
			t.Fatalf("v%d: bad crc or magic %d", version, payload[0])
		}
		if offset != 1 || !bytes.HasSuffix(payload, []byte("w")) || r.Len() != 0 {
			t.Fatalf("v%d: fetch from offset 1 = offset %d payload %q, %d more bytes; want only offset 1 (w)", version, offset, payload, r.Len())
		}
	}
}

// Consumers resolve the earliest/latest offsets with ListOffsets before
// their first fetch; without it real clients can't consume at all.
func TestKafka_ListOffsets_EarliestAndLatest(t *testing.T) {
	conn := startKafkaWithRecords(t, []config.KafkaRecord{{Value: "a"}, {Value: "b"}, {Value: "c"}})
	for _, version := range []int16{0, 1} {
		for _, tc := range []struct {
			timestamp, want int64
		}{{-2, 0}, {-1, 3}} {
			body := new(bytes.Buffer)
			_ = binary.Write(body, binary.BigEndian, int32(-1)) // replica id
			_ = binary.Write(body, binary.BigEndian, int32(1))
			body.Write(kafkaString("orders"))
			_ = binary.Write(body, binary.BigEndian, int32(1))
			_ = binary.Write(body, binary.BigEndian, int32(0)) // partition
			_ = binary.Write(body, binary.BigEndian, tc.timestamp)
			if version == 0 {
				_ = binary.Write(body, binary.BigEndian, int32(1)) // max offsets
			}
			r := kafkaRoundTrip(t, conn, 2, version, body.Bytes())
			var topics, partitions, partition int32
			var errorCode int16
			_ = binary.Read(r, binary.BigEndian, &topics)
			topic := readTestKafkaString(t, r)
			_ = binary.Read(r, binary.BigEndian, &partitions)
			_ = binary.Read(r, binary.BigEndian, &partition)
			_ = binary.Read(r, binary.BigEndian, &errorCode)
			var offset int64
			if version == 0 {
				var n int32
				_ = binary.Read(r, binary.BigEndian, &n)
			} else {
				var ts int64
				_ = binary.Read(r, binary.BigEndian, &ts)
			}
			_ = binary.Read(r, binary.BigEndian, &offset)
			if topics != 1 || topic != "orders" || partitions != 1 || partition != 0 || errorCode != 0 || offset != tc.want {
				t.Errorf("ListOffsets v%d timestamp %d: topics=%d topic=%q partitions=%d partition=%d error=%d offset=%d; want offset %d",
					version, tc.timestamp, topics, topic, partitions, partition, errorCode, offset, tc.want)
			}
		}
	}
}

func readTestKafkaString(t *testing.T, r *bytes.Reader) string {
	t.Helper()
	var n int16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil || n < 0 {
		t.Fatalf("read string length: %v (%d)", err, n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		t.Fatalf("read string: %v", err)
	}
	return string(b)
}
