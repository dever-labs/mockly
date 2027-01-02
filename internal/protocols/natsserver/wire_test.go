package natsserver_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	nats "github.com/nats-io/nats.go"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/natsserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

func connectWire(t *testing.T, url string) *nats.Conn {
	t.Helper()
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// TestNATS_Wire_CaptureInSubjectAndPayload checks a {name} capture in the
// mock subject is available to both the response subject and payload
// templates.
func TestNATS_Wire_CaptureInSubjectAndPayload(t *testing.T) {
	url := startServer(t, &config.NATSConfig{
		Enabled: true,
		Mocks: []config.NATSMock{{
			ID:      "order-created",
			Subject: "orders.{id}.created",
			Response: &config.NATSResponse{
				Subject: "orders.{{.request.params.id}}.ack",
				Payload: `{"id":"{{.request.params.id}}","body":"{{.body}}"}`,
			},
		}},
	})
	nc := connectWire(t, url)

	acks := make(chan *nats.Msg, 1)
	if _, err := nc.Subscribe("orders.*.ack", func(m *nats.Msg) { acks <- m }); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	if err := nc.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := nc.Publish("orders.o-17.created", []byte("hi")); err != nil {
		t.Fatalf("publish: %v", err)
	}
	select {
	case m := <-acks:
		if m.Subject != "orders.o-17.ack" {
			t.Errorf("response subject = %q, want orders.o-17.ack", m.Subject)
		}
		if want := `{"id":"o-17","body":"hi"}`; string(m.Data) != want {
			t.Errorf("response payload = %q, want %q", m.Data, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the templated response")
	}
}

// TestNATS_Wire_CaptureInRequestReply checks captures are rendered for a
// request/reply mock too.
func TestNATS_Wire_CaptureInRequestReply(t *testing.T) {
	url := startServer(t, &config.NATSConfig{
		Enabled: true,
		Mocks: []config.NATSMock{{
			ID:       "user-get",
			Subject:  "users.{uid}.get",
			Response: &config.NATSResponse{Payload: `user {{.request.params.uid}}`},
		}},
	})
	nc := connectWire(t, url)

	msg, err := nc.Request("users.u9.get", nil, 2*time.Second)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if string(msg.Data) != "user u9" {
		t.Errorf("reply = %q, want %q", msg.Data, "user u9")
	}
}

// TestNATS_Wire_ResponseDelay checks response.delay holds the reply back.
func TestNATS_Wire_ResponseDelay(t *testing.T) {
	const delay = 200 * time.Millisecond
	url := startServer(t, &config.NATSConfig{
		Enabled: true,
		Mocks: []config.NATSMock{{
			ID:       "slow",
			Subject:  "svc.slow",
			Response: &config.NATSResponse{Payload: "late", Delay: config.Duration{Duration: delay}},
		}},
	})
	nc := connectWire(t, url)

	start := time.Now()
	msg, err := nc.Request("svc.slow", nil, 5*time.Second)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if elapsed := time.Since(start); elapsed < delay {
		t.Errorf("reply arrived after %v, want at least the %v response delay", elapsed, delay)
	}
	if string(msg.Data) != "late" {
		t.Errorf("reply = %q, want late", msg.Data)
	}

	// A request that gives up before the delay gets no reply.
	if _, err := nc.Request("svc.slow", nil, delay/4); err != nats.ErrTimeout {
		t.Errorf("short request err = %v, want %v", err, nats.ErrTimeout)
	}
}

// TestNATS_Wire_JetStreamStoreDirPersists checks that with an explicit
// jetstream.store_dir, stream contents survive a restart of the server
// (unlike the default ephemeral temp dir), and re-declaring the same
// streams/buckets on the restart reuses them instead of failing.
func TestNATS_Wire_JetStreamStoreDirPersists(t *testing.T) {
	storeDir := t.TempDir()
	cfg := func() *config.NATSConfig {
		return &config.NATSConfig{
			Enabled: true,
			JetStream: &config.NATSJetStreamConfig{
				Enabled:   true,
				StoreDir:  storeDir,
				Streams:   []config.NATSStreamConfig{{Name: "EVENTS", Subjects: []string{"events.>"}}},
				KVBuckets: []config.NATSKVBucketConfig{{Bucket: "settings"}},
			},
		}
	}

	// run starts a server, runs fn against it, then stops it and waits for
	// Start to return (the store is flushed and closed by then).
	run := func(fn func(js nats.JetStreamContext)) {
		c := cfg()
		c.Port = freePort(t)
		log := logger.New(100)
		srv := natsserver.New(c, state.New(), scenarios.New(nil), log)
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() { errCh <- srv.Start(ctx) }()
		select {
		case <-srv.Ready():
		case err := <-errCh:
			cancel()
			t.Fatalf("server exited early: %v", err)
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatal("nats server never became ready")
		}
		nc, err := nats.Connect(fmt.Sprintf("nats://127.0.0.1:%d", c.Port))
		if err != nil {
			cancel()
			t.Fatalf("connect: %v", err)
		}
		js, err := nc.JetStream()
		if err != nil {
			nc.Close()
			cancel()
			t.Fatalf("jetstream: %v", err)
		}
		for _, e := range log.Entries() {
			if e.Method == "JETSTREAM_PROVISION_ERR" {
				t.Errorf("provisioning the declared streams/buckets failed: %s", e.Body)
			}
		}
		fn(js)
		nc.Close()
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("server stopped with error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("nats server did not stop")
		}
	}

	run(func(js nats.JetStreamContext) {
		if _, err := js.Publish("events.created", []byte("persisted")); err != nil {
			t.Fatalf("publish: %v", err)
		}
		kv, err := js.KeyValue("settings")
		if err != nil {
			t.Fatalf("kv bucket: %v", err)
		}
		if _, err := kv.Put("mode", []byte("dark")); err != nil {
			t.Fatalf("kv put: %v", err)
		}
	})

	run(func(js nats.JetStreamContext) {
		info, err := js.StreamInfo("EVENTS")
		if err != nil {
			t.Fatalf("stream info after restart: %v", err)
		}
		if info.State.Msgs != 1 {
			t.Fatalf("stream has %d messages after restart, want 1", info.State.Msgs)
		}
		msg, err := js.GetMsg("EVENTS", 1)
		if err != nil {
			t.Fatalf("get message after restart: %v", err)
		}
		if string(msg.Data) != "persisted" {
			t.Errorf("message after restart = %q, want persisted", msg.Data)
		}
		kv, err := js.KeyValue("settings")
		if err != nil {
			t.Fatalf("kv bucket after restart: %v", err)
		}
		entry, err := kv.Get("mode")
		if err != nil {
			t.Fatalf("kv get after restart: %v", err)
		}
		if string(entry.Value()) != "dark" {
			t.Errorf("kv value after restart = %q, want dark", entry.Value())
		}
	})
}
