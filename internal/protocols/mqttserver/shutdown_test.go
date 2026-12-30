package mqttserver_test

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/mqttserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// TestMQTTServer_StopsWhileClientsDisconnect: clients dropping their
// connections at the moment the server is stopped must not hang the stop.
// mochi-mqtt's own close path could deadlock on its clients lock when a
// client disconnected during it (seen on Windows CI). The window is too
// narrow to hit on demand, so this is a smoke test of that shutdown path.
func TestMQTTServer_StopsWhileClientsDisconnect(t *testing.T) {
	for round := range 20 {
		port := freePort(t)
		srv := mqttserver.New(&config.MQTTConfig{Enabled: true, Port: port},
			state.New(), scenarios.New(nil), logger.New(100))
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan error, 1)
		go func() { stopped <- srv.Start(ctx) }()
		select {
		case <-srv.Ready():
		case err := <-stopped:
			cancel()
			t.Fatalf("round %d: mqtt server exited before it was ready: %v", round, err)
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatalf("round %d: mqtt server never became ready", round)
		}

		addr := fmt.Sprintf("127.0.0.1:%d", port)
		conns := make([]net.Conn, 20)
		for i := range conns {
			conns[i] = connectMQTT(t, addr, fmt.Sprintf("c-%d-%d", round, i))
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for _, c := range conns {
			wg.Go(func() {
				<-start
				_ = c.Close()
			})
		}
		close(start)
		cancel()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			t.Fatalf("round %d: mqtt server still running 10s after cancel", round)
		}
		wg.Wait()
	}
}
