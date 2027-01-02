package kafkaserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/connguard"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

type MessageStore struct {
	mu       sync.RWMutex
	messages []config.ProducedKafkaMessage
	maxSize  int
}

func newMessageStore(maxSize int) *MessageStore {
	if maxSize <= 0 {
		maxSize = 1000
	}
	return &MessageStore{maxSize: maxSize}
}

// NewMessageStore creates a new MessageStore with the given capacity. Exported for testing.
func NewMessageStore(maxSize int) *MessageStore { return newMessageStore(maxSize) }

func (m *MessageStore) Add(msg config.ProducedKafkaMessage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.messages) >= m.maxSize {
		m.messages = m.messages[1:]
	}
	m.messages = append(m.messages, msg)
}

func (m *MessageStore) All() []config.ProducedKafkaMessage {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]config.ProducedKafkaMessage(nil), m.messages...)
}

func (m *MessageStore) Clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messages = nil
}

type Server struct {
	cfg       *config.KafkaConfig
	store     *state.Store
	scenarios *scenarios.Store
	log       *logger.Logger

	mu       sync.RWMutex
	mocks    []config.KafkaMock
	messages *MessageStore
	listener net.Listener
}

func New(cfg *config.KafkaConfig, store *state.Store, sc *scenarios.Store, log *logger.Logger) *Server {
	return &Server{cfg: cfg, store: store, scenarios: sc, log: log, mocks: append([]config.KafkaMock(nil), cfg.Mocks...), messages: newMessageStore(1000)}
}

func (s *Server) SetMocks(mocks []config.KafkaMock) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mocks = append([]config.KafkaMock(nil), mocks...)
}

func (s *Server) GetMocks() []config.KafkaMock {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]config.KafkaMock(nil), s.mocks...)
}

func (s *Server) GetMessageStore() *MessageStore { return s.messages }

func (s *Server) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", s.cfg.Port))
	if err != nil {
		return fmt.Errorf("kafka server listen :%d: %w", s.cfg.Port, err)
	}
	s.listener = ln
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			default:
				return err
			}
		}
		go s.handleConn(conn)
	}
}

func (s *Server) handleConn(conn net.Conn) {
	defer conn.Close() //nolint:errcheck
	defer connguard.Recover(s.log, "kafka")
	reader := bufio.NewReader(conn)
	for {
		var size int32
		if err := binary.Read(reader, binary.BigEndian, &size); err != nil {
			return
		}
		if size < 0 || size > 10*1024*1024 {
			return
		}
		buf := make([]byte, size)
		if _, err := io.ReadFull(reader, buf); err != nil {
			return
		}
		resp, err := s.handleRequest(buf)
		if err != nil {
			return
		}
		_, _ = conn.Write(resp)
	}
}

func (s *Server) handleRequest(buf []byte) ([]byte, error) {
	fault := s.scenarios.EffectiveKafkaFault()
	if fault != nil && fault.Delay.Duration > 0 {
		time.Sleep(fault.Delay.Duration)
	}

	r := bytes.NewReader(buf)
	var apiKey, apiVersion int16
	var correlationID int32
	_ = binary.Read(r, binary.BigEndian, &apiKey)
	_ = binary.Read(r, binary.BigEndian, &apiVersion)
	_ = binary.Read(r, binary.BigEndian, &correlationID)
	clientID := readKafkaString(r)
	_ = clientID
	var body []byte
	switch apiKey {
	case 18:
		body = buildApiVersionsResponse(apiVersion)
	case 3:
		body = s.buildMetadataResponse(r)
	case 0:
		body = s.handleProduce(r, fault)
	case 1:
		body = s.handleFetch(r, apiVersion, fault)
	case 2:
		body = s.handleListOffsets(r, apiVersion)
	default:
		body = []byte{}
	}
	out := new(bytes.Buffer)
	_ = binary.Write(out, binary.BigEndian, int32(4+len(body)))
	_ = binary.Write(out, binary.BigEndian, correlationID)
	out.Write(body)
	return out.Bytes(), nil
}

// Kafka error code for a request version the broker does not support.
const errUnsupportedVersion int16 = 35

// maxFetchVersion is the highest Fetch version served. v4 is the first
// that carries RecordBatch (magic 2) records, the only message format with
// record headers; v0-v3 are answered with a v0 MessageSet, which cannot.
const maxFetchVersion = 4

// buildApiVersionsResponse answers ApiVersions in its v0 format, the only
// one served. A client asking for a newer version gets UNSUPPORTED_VERSION
// with the same list, as a real broker does, so it can retry at v0 instead
// of misreading a v0 body as the version it asked for.
func buildApiVersionsResponse(apiVersion int16) []byte {
	out := new(bytes.Buffer)
	errorCode := int16(0)
	if apiVersion > 0 {
		errorCode = errUnsupportedVersion
	}
	_ = binary.Write(out, binary.BigEndian, errorCode)
	apis := []struct{ key, maxVersion int16 }{{0, 0}, {1, maxFetchVersion}, {2, 1}, {3, 0}, {18, 0}}
	_ = binary.Write(out, binary.BigEndian, int32(len(apis)))
	for _, api := range apis {
		_ = binary.Write(out, binary.BigEndian, api.key)
		_ = binary.Write(out, binary.BigEndian, int16(0))
		_ = binary.Write(out, binary.BigEndian, api.maxVersion)
	}
	return out.Bytes()
}

func (s *Server) buildMetadataResponse(r *bytes.Reader) []byte {
	topics, all := readKafkaTopics(r)
	if all {
		topics = s.mockedTopicNames()
	}
	out := new(bytes.Buffer)
	_ = binary.Write(out, binary.BigEndian, int32(1))
	_ = binary.Write(out, binary.BigEndian, int32(1))
	writeKafkaString(out, "localhost")
	_ = binary.Write(out, binary.BigEndian, int32(s.cfg.Port))
	_ = binary.Write(out, binary.BigEndian, int32(len(topics)))
	for _, topic := range topics {
		_ = binary.Write(out, binary.BigEndian, int16(0))
		writeKafkaString(out, topic)
		// Metadata v0 (the only version served) has no is_internal byte
		// here; writing one shifted every later field for real clients.
		_ = binary.Write(out, binary.BigEndian, int32(1))
		_ = binary.Write(out, binary.BigEndian, int16(0))
		_ = binary.Write(out, binary.BigEndian, int32(0))
		_ = binary.Write(out, binary.BigEndian, int32(1))
		_ = binary.Write(out, binary.BigEndian, int32(1))
		_ = binary.Write(out, binary.BigEndian, int32(1))
		_ = binary.Write(out, binary.BigEndian, int32(1))
		_ = binary.Write(out, binary.BigEndian, int32(1))
	}
	return out.Bytes()
}

// Kafka error codes used in Produce responses.
const (
	errCorruptMessage   int16 = 2
	errMessageTooLarge  int16 = 10
	maxProduceRecordSet       = 10 * 1024 * 1024
)

type produceResult struct {
	topic     string
	partition int32
	errorCode int16 // -1 means "not set": success unless a fault fires
}

// handleProduce answers a Produce v0 request (the only version advertised by
// ApiVersions): [topic [partition error_code base_offset]].
//
// A record set whose length is over maxProduceRecordSet (or negative) is not
// read or stored; that partition is answered with MESSAGE_TOO_LARGE (or
// CORRUPT_MESSAGE for a negative length). Its bytes cannot be skipped, so any
// partitions after it in the request are unreadable and get no response;
// partitions before it are handled normally.
func (s *Server) handleProduce(r *bytes.Reader, fault *config.KafkaFault) []byte {
	var requiredAcks int16
	var timeout int32
	_ = binary.Read(r, binary.BigEndian, &requiredAcks)
	_ = binary.Read(r, binary.BigEndian, &timeout)
	numTopics := readArrayLen(r)
	var responses []produceResult
topics:
	for i := 0; i < numTopics; i++ {
		topic := readKafkaString(r)
		numPartitions := readArrayLen(r)
		for j := 0; j < numPartitions; j++ {
			var partition int32
			var recordSetLen int32
			_ = binary.Read(r, binary.BigEndian, &partition)
			_ = binary.Read(r, binary.BigEndian, &recordSetLen)
			if recordSetLen < 0 || recordSetLen > maxProduceRecordSet {
				code := errMessageTooLarge
				if recordSetLen < 0 {
					code = errCorruptMessage
				}
				responses = append(responses, produceResult{topic: topic, partition: partition, errorCode: code})
				break topics
			}
			recordSet := make([]byte, recordSetLen)
			_, _ = io.ReadFull(r, recordSet)
			key, value := parseMessageSet(recordSet)
			s.messages.Add(config.ProducedKafkaMessage{ID: fmt.Sprintf("%d", time.Now().UnixNano()), Topic: topic, Partition: partition, Key: key, Value: value, Timestamp: time.Now().UTC().Format(time.RFC3339)})
			s.log.Log(logger.Entry{Protocol: "kafka", Method: "PRODUCE", Path: topic, Status: 0, Body: value})
			responses = append(responses, produceResult{topic: topic, partition: partition, errorCode: -1})
		}
	}
	out := new(bytes.Buffer)
	_ = binary.Write(out, binary.BigEndian, int32(len(responses)))
	for _, resp := range responses {
		writeKafkaString(out, resp.topic)
		_ = binary.Write(out, binary.BigEndian, int32(1))
		_ = binary.Write(out, binary.BigEndian, resp.partition)
		errorCode := resp.errorCode
		if errorCode < 0 {
			errorCode = 0
			if fault != nil && s.scenarios.RollFault(fault.ErrorRate) {
				errorCode = fault.ErrorCode
				if errorCode == 0 {
					errorCode = 5
				}
			}
		}
		_ = binary.Write(out, binary.BigEndian, errorCode)
		_ = binary.Write(out, binary.BigEndian, int64(0))
	}
	return out.Bytes()
}

type fetchPartition struct {
	topic       string
	fetchOffset int64
}

// handleFetch answers a Fetch request of versions 0 through maxFetchVersion
// with one partition (0) per requested topic holding the matching mock's
// records, numbered from offset 0. Only records at or after the requested
// partition's fetch offset are returned, and the high watermark is the
// record count, so a consumer that has read them all gets an empty set
// instead of the same records forever.
//
// v1+ adds throttle_time_ms, v3+ the request's max_bytes, and v4+ the
// request's isolation_level and the response's last_stable_offset and
// aborted transactions. v4+ carries records as a RecordBatch (with
// headers); older versions as a v0 MessageSet (without).
func (s *Server) handleFetch(r *bytes.Reader, apiVersion int16, fault *config.KafkaFault) []byte {
	var replicaID, maxWait, minBytes, maxBytes int32
	_ = binary.Read(r, binary.BigEndian, &replicaID)
	_ = binary.Read(r, binary.BigEndian, &maxWait)
	_ = binary.Read(r, binary.BigEndian, &minBytes)
	if apiVersion >= 3 {
		_ = binary.Read(r, binary.BigEndian, &maxBytes)
	}
	if apiVersion >= 4 {
		var isolationLevel int8
		_ = binary.Read(r, binary.BigEndian, &isolationLevel)
	}
	numTopics := max(readArrayLen(r), 0)
	requests := make([]fetchPartition, 0, numTopics)
	for i := 0; i < numTopics; i++ {
		req := fetchPartition{topic: readKafkaString(r)}
		numPartitions := readArrayLen(r)
		for j := 0; j < numPartitions && r.Len() > 0; j++ {
			var partition int32
			var fetchOffset int64
			var partitionMaxBytes int32
			_ = binary.Read(r, binary.BigEndian, &partition)
			_ = binary.Read(r, binary.BigEndian, &fetchOffset)
			_ = binary.Read(r, binary.BigEndian, &partitionMaxBytes)
			if j == 0 {
				req.fetchOffset = fetchOffset
			}
		}
		requests = append(requests, req)
	}
	// Each topic's records, and the matched mocks' longest delay, which is
	// waited once for the whole request rather than once per topic.
	recordsByTopic := make([][]config.KafkaRecord, len(requests))
	var delay time.Duration
	for i, req := range requests {
		if mock, ok := s.matchMock(req.topic); ok {
			recordsByTopic[i] = mock.Records
			delay = max(delay, mock.Delay.Duration)
		}
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	out := new(bytes.Buffer)
	if apiVersion >= 1 {
		_ = binary.Write(out, binary.BigEndian, int32(0)) // throttle_time_ms
	}
	_ = binary.Write(out, binary.BigEndian, int32(len(requests)))
	for i, req := range requests {
		writeKafkaString(out, req.topic)
		_ = binary.Write(out, binary.BigEndian, int32(1))
		_ = binary.Write(out, binary.BigEndian, int32(0))
		errorCode := int16(0)
		records := recordsByTopic[i]
		highWatermark := int64(len(records))
		var recordSet []byte
		if fault != nil && s.scenarios.RollFault(fault.ErrorRate) {
			errorCode = fault.ErrorCode
			if errorCode == 0 {
				errorCode = 5
			}
		} else if apiVersion >= 4 {
			recordSet = buildRecordBatch(records, req.fetchOffset)
		} else {
			recordSet = buildMessageSet(records, req.fetchOffset)
		}
		_ = binary.Write(out, binary.BigEndian, errorCode)
		_ = binary.Write(out, binary.BigEndian, highWatermark)
		if apiVersion >= 4 {
			_ = binary.Write(out, binary.BigEndian, highWatermark) // last_stable_offset
			_ = binary.Write(out, binary.BigEndian, int32(0))      // aborted_transactions
		}
		_ = binary.Write(out, binary.BigEndian, int32(len(recordSet)))
		out.Write(recordSet)
	}
	return out.Bytes()
}

// handleListOffsets answers ListOffsets v0 and v1, which consumers use to
// resolve the earliest (-2) and latest (-1) offsets before fetching. The
// single partition's offsets run from 0 to the matching mock's record
// count; a timestamp lookup answers the earliest offset.
func (s *Server) handleListOffsets(r *bytes.Reader, apiVersion int16) []byte {
	var replicaID int32
	_ = binary.Read(r, binary.BigEndian, &replicaID)
	numTopics := max(readArrayLen(r), 0)
	out := new(bytes.Buffer)
	_ = binary.Write(out, binary.BigEndian, int32(numTopics))
	for i := 0; i < numTopics; i++ {
		topic := readKafkaString(r)
		numPartitions := max(readArrayLen(r), 0)
		writeKafkaString(out, topic)
		_ = binary.Write(out, binary.BigEndian, int32(numPartitions))
		latest := int64(0)
		if mock, ok := s.matchMock(topic); ok {
			latest = int64(len(mock.Records))
		}
		for j := 0; j < numPartitions; j++ {
			var partition int32
			var timestamp int64
			_ = binary.Read(r, binary.BigEndian, &partition)
			_ = binary.Read(r, binary.BigEndian, &timestamp)
			if apiVersion == 0 {
				var maxOffsets int32
				_ = binary.Read(r, binary.BigEndian, &maxOffsets)
			}
			offset := int64(0)
			if timestamp == -1 {
				offset = latest
			}
			_ = binary.Write(out, binary.BigEndian, partition)
			if partition != 0 {
				_ = binary.Write(out, binary.BigEndian, errUnknownTopicOrPartition)
			} else {
				_ = binary.Write(out, binary.BigEndian, int16(0))
			}
			if apiVersion == 0 {
				_ = binary.Write(out, binary.BigEndian, int32(1)) // offsets
				_ = binary.Write(out, binary.BigEndian, offset)
			} else {
				_ = binary.Write(out, binary.BigEndian, int64(-1)) // timestamp
				_ = binary.Write(out, binary.BigEndian, offset)
			}
		}
	}
	return out.Bytes()
}

// errUnknownTopicOrPartition answers a partition other than the single
// partition 0 every topic has.
const errUnknownTopicOrPartition int16 = 3

// buildMessageSet encodes records from fromOffset on as a v0 MessageSet
// (magic 0: key and value only, no timestamp or headers).
func buildMessageSet(records []config.KafkaRecord, fromOffset int64) []byte {
	out := new(bytes.Buffer)
	for i, record := range records {
		if int64(i) < fromOffset {
			continue
		}
		msg := new(bytes.Buffer)
		msg.WriteByte(0)
		msg.WriteByte(0)
		writeKafkaBytes(msg, nullableBytes(record.Key))
		writeKafkaBytes(msg, []byte(record.Value))
		payload := msg.Bytes()
		crc := crc32.ChecksumIEEE(payload)
		_ = binary.Write(out, binary.BigEndian, int64(i))
		_ = binary.Write(out, binary.BigEndian, int32(len(payload)+4))
		_ = binary.Write(out, binary.BigEndian, crc)
		out.Write(payload)
	}
	return out.Bytes()
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// buildRecordBatch encodes records from fromOffset on as one RecordBatch
// (magic 2), the format that carries record headers. Headers are written in
// key order so the encoding is deterministic. It returns nil when there are
// no records to send.
func buildRecordBatch(records []config.KafkaRecord, fromOffset int64) []byte {
	if fromOffset < 0 {
		fromOffset = 0
	}
	if fromOffset >= int64(len(records)) {
		return nil
	}
	selected := records[fromOffset:]
	now := time.Now().UnixMilli()

	body := new(bytes.Buffer)                                        // attributes to the end: the part the CRC covers
	_ = binary.Write(body, binary.BigEndian, int16(0))               // attributes: no compression
	_ = binary.Write(body, binary.BigEndian, int32(len(selected)-1)) // last offset delta
	_ = binary.Write(body, binary.BigEndian, now)                    // base timestamp
	_ = binary.Write(body, binary.BigEndian, now)                    // max timestamp
	_ = binary.Write(body, binary.BigEndian, int64(-1))              // producer id
	_ = binary.Write(body, binary.BigEndian, int16(-1))              // producer epoch
	_ = binary.Write(body, binary.BigEndian, int32(-1))              // base sequence
	_ = binary.Write(body, binary.BigEndian, int32(len(selected)))   // record count
	for i, record := range selected {
		rec := new(bytes.Buffer)
		rec.WriteByte(0)           // attributes
		writeVarint(rec, 0)        // timestamp delta
		writeVarint(rec, int64(i)) // offset delta
		if record.Key == "" {
			writeVarint(rec, -1)
		} else {
			writeVarintBytes(rec, []byte(record.Key))
		}
		writeVarintBytes(rec, []byte(record.Value))
		keys := make([]string, 0, len(record.Headers))
		for k := range record.Headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		writeVarint(rec, int64(len(keys)))
		for _, k := range keys {
			writeVarintBytes(rec, []byte(k))
			writeVarintBytes(rec, []byte(record.Headers[k]))
		}
		writeVarint(body, int64(rec.Len()))
		body.Write(rec.Bytes())
	}

	out := new(bytes.Buffer)
	_ = binary.Write(out, binary.BigEndian, fromOffset)              // base offset
	_ = binary.Write(out, binary.BigEndian, int32(4+1+4+body.Len())) // batch length: epoch, magic, crc, body
	_ = binary.Write(out, binary.BigEndian, int32(0))                // partition leader epoch
	out.WriteByte(2)                                                 // magic
	_ = binary.Write(out, binary.BigEndian, crc32.Checksum(body.Bytes(), castagnoli))
	out.Write(body.Bytes())
	return out.Bytes()
}

// writeVarint writes v zigzag-encoded, as RecordBatch records do.
func writeVarint(w *bytes.Buffer, v int64) {
	var buf [binary.MaxVarintLen64]byte
	w.Write(buf[:binary.PutVarint(buf[:], v)])
}

func writeVarintBytes(w *bytes.Buffer, b []byte) {
	writeVarint(w, int64(len(b)))
	w.Write(b)
}

func nullableBytes(s string) []byte {
	if s == "" {
		return nil
	}
	return []byte(s)
}

func parseMessageSet(recordSet []byte) (string, string) {
	if len(recordSet) < 26 {
		return "", string(recordSet)
	}
	r := bytes.NewReader(recordSet)
	var offset int64
	var msgSize int32
	var crc uint32
	var magic, attrs byte
	_ = binary.Read(r, binary.BigEndian, &offset)
	_ = binary.Read(r, binary.BigEndian, &msgSize)
	_ = binary.Read(r, binary.BigEndian, &crc)
	_ = binary.Read(r, binary.BigEndian, &magic)
	_ = binary.Read(r, binary.BigEndian, &attrs)
	_, _, _, _, _ = offset, msgSize, crc, magic, attrs
	key := readKafkaBytes(r)
	value := readKafkaBytes(r)
	return string(key), string(value)
}

// mockedTopicNames returns the literal topic names of the mocks (not the
// wildcard or regex patterns, which name no topic), for a Metadata request
// asking for every topic.
func (s *Server) mockedTopicNames() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	seen := map[string]bool{}
	for _, m := range s.mocks {
		if m.Topic == "" || strings.Contains(m.Topic, "*") || strings.HasPrefix(m.Topic, "re:") || seen[m.Topic] {
			continue
		}
		seen[m.Topic] = true
		out = append(out, m.Topic)
	}
	return out
}

func (s *Server) matchMock(topic string) (config.KafkaMock, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, m := range s.mocks {
		if m.State != nil {
			if !engine.MatchState(m.State, s.store, m.Source) {
				continue
			}
		}
		if matchKafkaTopic(m.Topic, topic) {
			return m, true
		}
	}
	return config.KafkaMock{}, false
}

func matchKafkaTopic(pattern, topic string) bool {
	if pattern == "" || pattern == "*" {
		return true
	}
	if strings.HasPrefix(pattern, "re:") {
		re, err := regexp.Compile(pattern[3:])
		if err != nil {
			return false
		}
		return re.MatchString(topic)
	}
	if strings.Contains(pattern, "*") {
		parts := strings.SplitN(pattern, "*", 2)
		return strings.HasPrefix(topic, parts[0]) && (parts[1] == "" || strings.HasSuffix(topic, parts[1]))
	}
	return pattern == topic
}

func readKafkaString(r *bytes.Reader) string {
	var n int16
	_ = binary.Read(r, binary.BigEndian, &n)
	if n <= 0 {
		return ""
	}
	buf := make([]byte, n)
	_, _ = io.ReadFull(r, buf)
	return string(buf)
}

func writeKafkaString(w io.Writer, s string) {
	_ = binary.Write(w, binary.BigEndian, int16(len(s)))
	_, _ = w.Write([]byte(s))
}

func readKafkaBytes(r *bytes.Reader) []byte {
	var n int32
	_ = binary.Read(r, binary.BigEndian, &n)
	if n < 0 {
		return nil
	}
	n = min(n, int32(r.Len()))
	buf := make([]byte, n)
	_, _ = io.ReadFull(r, buf)
	return buf
}

func writeKafkaBytes(w io.Writer, b []byte) {
	if b == nil {
		_ = binary.Write(w, binary.BigEndian, int32(-1))
		return
	}
	_ = binary.Write(w, binary.BigEndian, int32(len(b)))
	_, _ = w.Write(b)
}

// readKafkaTopics reads a Metadata request's topic array. all is true for
// a null (-1) array, "every topic" in v1+, and for an empty one, which is
// what "every topic" is in v0.
func readKafkaTopics(r *bytes.Reader) (topics []string, all bool) {
	n := readArrayLen(r)
	if n <= 0 {
		return nil, true
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, readKafkaString(r))
	}
	return out, false
}

// maxArrayLen caps how many topics or partitions one request may name.
const maxArrayLen = 1000

// readArrayLen reads an array length and clamps it to what the request can
// hold: a null (-1) or negative length is -1, and a length over the bytes
// left or over maxArrayLen is clamped, so a hostile length can neither make
// the server allocate without bound nor loop over nothing.
func readArrayLen(r *bytes.Reader) int {
	var n int32
	if err := binary.Read(r, binary.BigEndian, &n); err != nil || n < 0 {
		return -1
	}
	return min(int(n), r.Len(), maxArrayLen)
}

func (s *Server) StatusInfo() map[string]interface{} {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return map[string]interface{}{"protocol": "kafka", "enabled": s.cfg.Enabled, "port": s.cfg.Port, "mocks": len(s.mocks), "messages": len(s.messages.All())}
}
