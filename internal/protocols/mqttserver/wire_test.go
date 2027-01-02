package mqttserver_test

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/mqttserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// wirePublish is one PUBLISH packet as a subscriber receives it.
type wirePublish struct {
	topic, payload string
	qos            byte
	retain         bool
	packetID       uint16
}

// subscribeMQTTQoS subscribes to topic at the requested maximum QoS.
func subscribeMQTTQoS(t *testing.T, conn net.Conn, topic string, qos byte) {
	t.Helper()
	body := []byte{0x00, 0x01}
	body = append(body, mqttString(topic)...)
	body = append(body, qos)
	writeMQTTPacket(t, conn, 0x82, body)
	header, resp := readMQTTPacket(t, conn)
	if header>>4 != 9 || len(resp) != 3 || resp[2] != qos {
		t.Fatalf("unexpected SUBACK header=%#x body=%v (want granted QoS %d)", header, resp, qos)
	}
}

// readWirePublish reads one PUBLISH, decoding its QoS, retain flag and (for
// QoS > 0) packet identifier.
func readWirePublish(t *testing.T, conn net.Conn) wirePublish {
	t.Helper()
	header, body := readMQTTPacket(t, conn)
	if header>>4 != 3 {
		t.Fatalf("unexpected MQTT packet header %#x, want PUBLISH", header)
	}
	p := wirePublish{qos: (header >> 1) & 0x03, retain: header&0x01 != 0}
	topicLen := int(body[0])<<8 | int(body[1])
	p.topic = string(body[2 : 2+topicLen])
	rest := body[2+topicLen:]
	if p.qos > 0 {
		p.packetID = uint16(rest[0])<<8 | uint16(rest[1])
		rest = rest[2:]
	}
	p.payload = string(rest)
	return p
}

func startWireServer(t *testing.T, mocks []config.MQTTMock) (string, *logger.Logger) {
	t.Helper()
	port := freePort(t)
	log := logger.New(100)
	srv := mqttserver.New(&config.MQTTConfig{Enabled: true, Port: port, Mocks: mocks}, state.New(), scenarios.New(nil), log)
	startServer(t, srv)
	return fmt.Sprintf("127.0.0.1:%d", port), log
}

func uniqueID(prefix string) string { return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano()) }

// TestMQTT_Wire_TemplatedTopicAndPayload publishes to a topic with a {name}
// capture and checks the response topic and payload are rendered from it —
// the docs' device-command example.
func TestMQTT_Wire_TemplatedTopicAndPayload(t *testing.T) {
	addr, _ := startWireServer(t, []config.MQTTMock{{
		ID:    "device-command",
		Topic: "devices/{device_id}/command",
		Response: &config.MQTTResponse{
			Topic:   "devices/{{.request.params.device_id}}/ack",
			Payload: `{"device":"{{.request.params.device_id}}","got":"{{.body}}"}`,
		},
	}})

	sub := connectMQTT(t, addr, uniqueID("sub"))
	defer sub.Close() //nolint:errcheck
	subscribeMQTT(t, sub, "devices/+/ack")
	pub := connectMQTT(t, addr, uniqueID("pub"))
	defer pub.Close() //nolint:errcheck

	publishMQTT(t, pub, "devices/sensor-42/command", "reboot")
	got := readWirePublish(t, sub)
	if got.topic != "devices/sensor-42/ack" {
		t.Errorf("response topic = %q, want devices/sensor-42/ack", got.topic)
	}
	if want := `{"device":"sensor-42","got":"reboot"}`; got.payload != want {
		t.Errorf("response payload = %q, want %q", got.payload, want)
	}
}

// TestMQTT_Wire_ResponseQoSAndRetain checks response.qos reaches a QoS 1
// subscriber as a QoS 1 PUBLISH, and response.retain makes the broker keep
// the response for a subscriber that arrives later.
func TestMQTT_Wire_ResponseQoSAndRetain(t *testing.T) {
	addr, _ := startWireServer(t, []config.MQTTMock{{
		ID:       "status",
		Topic:    "status/request",
		Response: &config.MQTTResponse{Topic: "status/current", Payload: "online", QoS: 1, Retain: true},
	}})

	sub := connectMQTT(t, addr, uniqueID("sub"))
	defer sub.Close() //nolint:errcheck
	subscribeMQTTQoS(t, sub, "status/current", 1)
	pub := connectMQTT(t, addr, uniqueID("pub"))
	defer pub.Close() //nolint:errcheck

	publishMQTT(t, pub, "status/request", "")
	live := readWirePublish(t, sub)
	if live.topic != "status/current" || live.payload != "online" {
		t.Fatalf("live response = %+v, want status/current \"online\"", live)
	}
	if live.qos != 1 {
		t.Errorf("live response QoS = %d, want 1", live.qos)
	}
	if live.packetID == 0 {
		t.Error("QoS 1 response has no packet identifier")
	}
	// PUBACK it so the broker doesn't redeliver.
	writeMQTTPacket(t, sub, 0x40, []byte{byte(live.packetID >> 8), byte(live.packetID)})

	// A subscriber that arrives after the response gets it as a retained
	// message.
	late := connectMQTT(t, addr, uniqueID("late"))
	defer late.Close() //nolint:errcheck
	subscribeMQTT(t, late, "status/current")
	retained := readWirePublish(t, late)
	if retained.payload != "online" || !retained.retain {
		t.Errorf("late subscriber got %+v, want retained \"online\"", retained)
	}
}

// TestMQTT_Wire_WildcardResponseTopicNotPublished checks a response topic
// containing a wildcard is refused by the broker (a topic name must not
// contain + or #, [MQTT-3.3.2-2]) and logged as PUBLISH_ERR, instead of
// being delivered as an invalid PUBLISH. The docs once showed such a topic.
func TestMQTT_Wire_WildcardResponseTopicNotPublished(t *testing.T) {
	addr, log := startWireServer(t, []config.MQTTMock{
		{ID: "bad", Topic: "devices/+/command", Response: &config.MQTTResponse{Topic: "devices/+/ack", Payload: "bad"}},
		{ID: "good", Topic: "devices/ping", Response: &config.MQTTResponse{Topic: "devices/pong", Payload: "good"}},
	})

	sub := connectMQTT(t, addr, uniqueID("sub"))
	defer sub.Close() //nolint:errcheck
	subscribeMQTT(t, sub, "devices/#")
	pub := connectMQTT(t, addr, uniqueID("pub"))
	defer pub.Close() //nolint:errcheck

	publishMQTT(t, pub, "devices/d1/command", "x")
	// The subscriber also sees the inbound publishes themselves (devices/#);
	// skip those.
	readUntil := func(topic string) wirePublish {
		for {
			p := readWirePublish(t, sub)
			if p.topic == topic || strings.Contains(p.topic, "+") {
				return p
			}
		}
	}
	if p := readWirePublish(t, sub); p.topic != "devices/d1/command" {
		t.Fatalf("first publish = %+v, want the inbound devices/d1/command", p)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		found := false
		for _, e := range log.Entries() {
			if e.Method == "PUBLISH_ERR" && e.Path == "devices/+/ack" {
				found = true
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no PUBLISH_ERR logged for the wildcard response topic")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Nothing was published for the bad mock: the next response the
	// subscriber sees is the good mock's.
	publishMQTT(t, pub, "devices/ping", "y")
	if p := readUntil("devices/pong"); p.topic != "devices/pong" || p.payload != "good" {
		t.Fatalf("got %+v, want the good mock's devices/pong response (wildcard topic leaked)", p)
	}
}
