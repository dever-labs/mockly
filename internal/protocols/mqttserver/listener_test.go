package mqttserver

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
)

// dialMQTT connects an MQTT 3.1.1 client and reads its CONNACK.
func dialMQTT(t *testing.T, addr, clientID string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	body := append([]byte{0, 4, 'M', 'Q', 'T', 'T', 4, 0x02, 0, 30, 0, byte(len(clientID))}, clientID...)
	if _, err := conn.Write(append([]byte{0x10, byte(len(body))}, body...)); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	connack := make([]byte, 4)
	if _, err := io.ReadFull(conn, connack); err != nil || connack[0] != 0x20 || connack[3] != 0 {
		t.Fatalf("CONNACK = %v, %v", connack, err)
	}
	return conn
}

// TestTCPListener_CloseDisconnectsClientsItself checks the listener's Close
// disconnects every client of the listener without calling back into the
// broker: the broker's callback (Clients.GetByListener) takes the clients'
// read lock twice and deadlocks against a client removing itself in
// between (#520). Half the clients drop their connections as it closes.
func TestTCPListener_CloseDisconnectsClientsItself(t *testing.T) {
	broker := mqtt.New(nil)
	if err := broker.AddHook(new(auth.AllowHook), nil); err != nil {
		t.Fatal(err)
	}
	ln := &tcpListener{TCP: listeners.NewTCP(listeners.Config{ID: "tcp", Address: "127.0.0.1:0"}), broker: broker}
	if err := broker.AddListener(ln); err != nil {
		t.Fatal(err)
	}
	if err := broker.Serve(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Close() })

	const n = 10
	conns := make([]net.Conn, n)
	for i := range conns {
		conns[i] = dialMQTT(t, ln.Address(), string(rune('a'+i)))
	}
	for deadline := time.Now().Add(5 * time.Second); broker.Clients.Len() < n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d clients registered, want %d", broker.Clients.Len(), n)
		}
	}

	var dropped sync.WaitGroup
	for _, c := range conns[:n/2] {
		dropped.Go(func() { _ = c.Close() })
	}
	var calledBack atomic.Bool
	closed := make(chan struct{})
	go func() {
		ln.Close(func(string) { calledBack.Store(true) })
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("listener Close still running after 10s")
	}
	dropped.Wait()

	if calledBack.Load() {
		t.Error("Close called the broker's close callback, which can deadlock")
	}
	for _, cl := range broker.Clients.GetAll() {
		if cl.Net.Listener == "tcp" && !cl.Closed() {
			t.Errorf("client %q is still open after the listener closed", cl.ID)
		}
	}
	// The clients that stayed connected are disconnected by the server.
	for _, c := range conns[n/2:] {
		if _, err := io.ReadAll(c); err != nil {
			t.Errorf("reading from a disconnected client: %v", err)
		}
	}
}
