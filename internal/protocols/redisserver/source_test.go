package redisserver

import (
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
)

// A pack's Redis mock is logged with its pack: that is what a per-pack call
// count reads.
func TestRedisServer_LogsTheMatchedMocksSource(t *testing.T) {
	const pack = "reg.example/acme/cache"
	srv, port := newRedisServer([]config.RedisMock{{ID: "m1", Source: pack, Command: "GET", Key: "k",
		Response: config.RedisResponse{Type: "string", Value: "v"}}})
	stop := startRedis(t, srv)
	defer stop()
	if line := respRoundTrip(t, port, respCmd("GET", "k")); !strings.HasPrefix(line, "$") {
		t.Fatalf("reply %q", line)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(srv.log.EntriesByMockID("redis", pack, "m1")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := srv.log.EntriesByMockID("redis", pack, "m1"); len(got) != 1 || got[0].Method != "GET" || got[0].Path != "k" {
		t.Fatalf("entries for the pack's mock = %+v", got)
	}
}
