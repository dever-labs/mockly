package main

import (
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// redisGreeting is a Redis block on %d whose GET greeting answers value.
func redisGreeting(value string) string {
	return "protocols:\n  redis:\n    enabled: true\n    port: %d\n    mocks:\n" +
		"      - id: greeting\n        command: GET\n        key: greeting\n        response: {type: string, value: " + value + "}\n"
}

func wantRedisGreeting(t *testing.T, port int, value, what string) {
	t.Helper()
	if got, want := redisDo(t, port, "GET", "greeting"), fmt.Sprintf("$%d\r\n%s", len(value), value); got != want {
		t.Errorf("%s: GET greeting on :%d = %q, want %q", what, port, got, want)
	}
}

// TestE2EWatchReloadsNonHTTPServers drives --watch's reloaders (runServers'
// startServers) on the real servers: a local Redis and two packs each
// running Redis on a port of its own. A reload that edits all three — and
// swaps the packs' order in packs:, so each pack's own server is now at the
// other's index in Config.PackServers — is applied in place, and every
// server answers with its own source's new mocks.
func TestE2EWatchReloadsNonHTTPServers(t *testing.T) {
	ports := e2ePorts(t, 3)
	local := func(value string) string { return fmt.Sprintf(redisGreeting(value), ports[0]) }
	f := newPackFixture(t, local("local-1")+"packs:\n"+packEntry("team/a:1.0.0")+packEntry("team/b:1.0.0"))
	f.publishConfig("team/a:1.0.0", fmt.Sprintf(redisGreeting("a-1"), ports[1]))
	f.publishConfig("team/b:1.0.0", fmt.Sprintf(redisGreeting("b-1"), ports[2]))
	f.publishConfig("team/a:1.0.1", fmt.Sprintf(redisGreeting("a-2"), ports[1]))
	f.publishConfig("team/b:1.0.1", fmt.Sprintf(redisGreeting("b-2"), ports[2]))

	running := f.mustStart(pack.InstallOptions{})
	own := running.PackServers
	if len(own) != 2 || own[0].Source != f.host+"/team/a" || own[1].Source != f.host+"/team/b" ||
		own[0].Protocols.Redis == nil || own[1].Protocols.Redis == nil {
		t.Fatalf("setup: pack servers %+v, want team/a then team/b, each with its own Redis", own)
	}
	srv := e2eRun(t, running)
	wantRedisGreeting(t, ports[0], "local-1", "before the reload")
	wantRedisGreeting(t, ports[1], "a-1", "before the reload")
	wantRedisGreeting(t, ports[2], "b-1", "before the reload")

	writeTestFile(t, f.cfgPath, strings.ReplaceAll(local("local-2")+"packs:\n"+packEntry("team/b:1.0.1")+packEntry("team/a:1.0.1"), "HOST", f.host))
	f.mustRun(fetchCmd) // a running mockly reloads only what mockly.lock pins
	reloaded, err := testReload(t, f.cfgPath, false)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if own := reloaded.PackServers; len(own) != 2 || own[0].Source != f.host+"/team/b" {
		t.Fatalf("setup: reloaded pack servers %+v, want team/b first now", own)
	}
	if why := restartNeeded(running, reloaded.Config); why != "" {
		t.Fatalf("restartNeeded = %q, want the reload applied in place", why)
	}
	srv.reload(reloaded.Config)

	wantRedisGreeting(t, ports[0], "local-2", "local Redis after the reload")
	wantRedisGreeting(t, ports[1], "a-2", "team/a's own Redis after the reload")
	wantRedisGreeting(t, ports[2], "b-2", "team/b's own Redis after the reload")
}

// TestE2EWatchReloadsALocalTCPServer: a local TCP server's mocks are
// replaced by a reload, and a reload without the protocol's section leaves
// them alone.
func TestE2EWatchReloadsALocalTCPServer(t *testing.T) {
	port := e2ePorts(t, 1)[0]
	tcp := func(reply string) string {
		return fmt.Sprintf("protocols:\n  tcp:\n    enabled: true\n    port: %d\n    mocks:\n"+
			"      - id: ping\n        match: PING\n        response: %q\n        close: true\n", port, reply)
	}
	f := newPackFixture(t, tcp("PONG-1"))
	running := f.mustStart(pack.InstallOptions{})
	srv := e2eRun(t, running)
	if got := tcpDo(t, port, "PING"); got != "PONG-1" {
		t.Fatalf("before the reload: %q", got)
	}

	writeTestFile(t, f.cfgPath, tcp("PONG-2"))
	reloaded, err := testReload(t, f.cfgPath, false)
	if err != nil {
		t.Fatal(err)
	}
	srv.reload(reloaded.Config)
	if got := tcpDo(t, port, "PING"); got != "PONG-2" {
		t.Fatalf("after the reload: %q, want PONG-2", got)
	}

	// No tcp section at all: a no-op for the TCP server, not "no mocks".
	reloaded.Protocols.TCP = nil
	srv.reload(reloaded.Config)
	if got := tcpDo(t, port, "PING"); got != "PONG-2" {
		t.Fatalf("after a reload without tcp: %q, want PONG-2 still", got)
	}
}

// tcpDo sends payload to a TCP mock server and returns what it answers
// before closing the connection.
func tcpDo(t *testing.T, port int, payload string) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatalf("dial tcp: %v", err)
	}
	defer conn.Close() //nolint:errcheck // test
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, payload); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("tcp %q: %v (read %q)", payload, err, data)
	}
	return string(data)
}
