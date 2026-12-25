package main

// Helpers for the packs_e2e_*_test.go files: end-to-end regression tests for
// the pack-merge guarantees (#229). Each test goes through the real path —
// fixture registry → fetch → cache → LoadPackConfig → MergePacks, exactly as
// `mockly start` — and, wherever possible, starts the merged config's real
// protocol servers on free ports and talks to them with real clients.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime/pprof"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
	"github.com/dever-labs/mockly/internal/webhook"
)

// e2ePorts returns n distinct ports, ascending, that were free for both TCP
// and UDP a moment ago.
func e2ePorts(t *testing.T, n int) []int {
	t.Helper()
	var ports []int
	var held []io.Closer
	for len(ports) < n {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, ln)
		port := ln.Addr().(*net.TCPAddr).Port
		pc, err := net.ListenPacket("udp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue // taken for UDP: try another
		}
		held = append(held, pc)
		ports = append(ports, port)
		handOut(port)
	}
	for _, c := range held {
		c.Close() //nolint:errcheck,gosec // test
	}
	sort.Ints(ports)
	return ports
}

// handedOut holds the ports e2ePorts and freePorts have handed out: free
// when picked, and released for the test's servers to listen on. The
// kernel may hand one of them to the next listener on port 0 — the
// fixture's registry was, once, and the MQTT client connected to the
// registry instead of the broker (127.0.0.1:P is a closer match than the
// broker's [::]:P) and waited in vain for its CONNACK. See
// listenUnreserved.
var handedOut sync.Map // int -> struct{}

func handOut(port int) { handedOut.Store(port, struct{}{}) }

// listenUnreserved listens on a loopback port that e2ePorts and freePorts
// have not handed out.
func listenUnreserved(t *testing.T) net.Listener {
	t.Helper()
	var skipped []net.Listener
	defer func() {
		for _, l := range skipped {
			l.Close() //nolint:errcheck,gosec // test
		}
	}()
	for {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if _, taken := handedOut.Load(l.Addr().(*net.TCPAddr).Port); !taken {
			return l
		}
		skipped = append(skipped, l) // held, so the next try gets another
	}
}

// e2eFixture is newPackFixture for a config written with fmt verbs
// ("%[1]d" for a port).
func e2eFixture(t *testing.T, format string, args ...any) *packFixture {
	t.Helper()
	return newPackFixture(t, fmt.Sprintf(format, args...))
}

// build runs `mockly pack`'s build on a pack source whose entrypoint is the
// given mockly.yaml, and returns its error.
func (f *packFixture) build(nameTag, mocklyYAML string) error {
	f.t.Helper()
	dir := f.t.TempDir()
	writeTestFile(f.t, filepath.Join(dir, "pack.yaml"), "description: d\n")
	writeTestFile(f.t, filepath.Join(dir, "mockly.yaml"), mocklyYAML)
	ref, err := pack.ParseReference(f.host + "/" + nameTag)
	if err != nil {
		f.t.Fatal(err)
	}
	_, err = pack.Build(dir, ref, pack.BuildOptions{OutputPath: filepath.Join(dir, "p.tgz")})
	return err
}

// e2eStart is what `mockly start` has before it starts servers.
type e2eStart struct {
	cfg *config.Config
	// summary is the "→ Pack ..." lines of the start banner, stderr the
	// warnings printed while loading.
	summary, stderr string
}

// load does everything `mockly start` does up to starting the servers:
// install, load, merge, validate, and render the pack summary.
func (f *packFixture) load() (*e2eStart, error) {
	f.t.Helper()
	var proj *packProject
	var err error
	_, stderr := captureOutput(f.t, func() {
		proj, err = loadEffectiveProject(context.Background(), f.cfgPath, pack.InstallOptions{})
	})
	if err != nil {
		return nil, err
	}
	if errs := config.Validate(proj.cfg); len(errs) > 0 {
		return nil, fmt.Errorf("validation: %v", errs)
	}
	var summary bytes.Buffer
	printPackSummary(&summary, proj.merged)
	return &e2eStart{cfg: proj.cfg, summary: summary.String(), stderr: stderr}, nil
}

func (f *packFixture) mustLoad() *e2eStart {
	f.t.Helper()
	st, err := f.load()
	if err != nil {
		f.t.Fatalf("start: %v", err)
	}
	return st
}

// wantStartError loads the project and requires an error containing every
// one of wants.
func (f *packFixture) wantStartError(what string, wants ...string) {
	f.t.Helper()
	_, err := f.load()
	if err == nil {
		f.t.Fatalf("%s: start succeeded, want an error containing %q", what, wants)
	}
	wantAll(f.t, what+": error", err.Error(), wants...)
}

func wantAll(t *testing.T, what, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("%s does not contain %q:\n%s", what, w, got)
		}
	}
}

// localOnly loads the fixture's local config without its packs: what the
// user's own config is, for comparing against the merged one.
func (f *packFixture) localOnly() *config.Config {
	f.t.Helper()
	cfg, err := loadResolvedConfig(f.cfgPath)
	if err != nil {
		f.t.Fatal(err)
	}
	return cfg
}

// e2eServers are the running servers of a merged config.
type e2eServers struct {
	store *state.Store
	sc    *scenarios.Store
	wh    *webhook.Sender
	// primary are the servers of cfg.Protocols: those the management API
	// drives.
	primary *protocolServers
}

// udpProtocols are not waited for by dialling.
var udpProtocols = map[string]bool{"snmp": true, "coap": true, "sip": true, "dns": true}

// e2eRun starts the servers of cfg exactly as runServers does — those of
// cfg.Protocols and each pack's own (cfg.PackServers), sharing one runtime —
// waits for their ports, and stops them when the test ends.
func e2eRun(t *testing.T, cfg *config.Config) *e2eServers {
	t.Helper()
	store := state.New()
	engine.SetStore(store)
	engine.ResetSequences() // the counters are process-wide
	rt := serverRuntime{store: store, sc: scenarios.New(cfg.Scenarios), log: logger.New(500), wh: webhook.New(500)}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 100)
	blocks := []*config.ProtocolsConfig{&cfg.Protocols}
	for i := range cfg.PackServers {
		blocks = append(blocks, &cfg.PackServers[i].Protocols)
	}
	var tcpPorts []int
	var primary *protocolServers
	launched := 0
	for i, p := range blocks {
		note := ""
		if i > 0 {
			note = " (own server of pack " + cfg.PackServers[i-1].Label + ")"
		}
		if ps := startProtocols(ctx, errCh, p, rt, note); i == 0 {
			primary = ps
		}
		pv := reflect.ValueOf(p).Elem()
		for j := 0; j < pv.NumField(); j++ {
			if pv.Field(j).IsNil() || !pv.Field(j).Elem().FieldByName("Enabled").Bool() {
				continue
			}
			launched++
			proto, _, _ := strings.Cut(pv.Type().Field(j).Tag.Get("yaml"), ",")
			if !udpProtocols[proto] {
				tcpPorts = append(tcpPorts, int(pv.Field(j).Elem().FieldByName("Port").Int()))
			}
		}
		if p.HTTP != nil && p.HTTP.Enabled {
			for _, l := range p.HTTP.Listeners {
				tcpPorts = append(tcpPorts, l.Port)
			}
		}
	}
	t.Cleanup(func() {
		cancel()
		// Every server's Start has returned before the next test begins.
		deadline := time.After(15 * time.Second)
		for i := 0; i < launched; i++ {
			select {
			case <-errCh:
			case <-deadline:
				t.Errorf("servers still running 15s after cancel (%d of %d stopped); goroutines on stderr", i, launched)
				// Which server is stuck, and where: for diagnosing a flake.
				pprof.Lookup("goroutine").WriteTo(os.Stderr, 2) //nolint:errcheck,gosec // test diagnostics
				return
			}
		}
	})
	for _, port := range tcpPorts {
		waitForPort(t, errCh, port)
	}
	return &e2eServers{store: store, sc: rt.sc, wh: rt.wh, primary: primary}
}

func waitForPort(t *testing.T, errCh chan error, port int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
		if err == nil {
			conn.Close() //nolint:errcheck,gosec // test
			return
		}
		select {
		case serr := <-errCh:
			errCh <- serr // keep the count for the cleanup
			if serr != nil {
				t.Fatalf("a server failed to start: %v", serr)
			}
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("port %d never accepted a connection: %v", port, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// httpDo makes a request to a mock HTTP server on loopback.
func httpDo(t *testing.T, port int, method, path string) (status int, body string) {
	t.Helper()
	req, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s on :%d: %v", method, path, port, err)
	}
	defer resp.Body.Close() //nolint:errcheck // test
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(data)
}

// wantHTTP requires a request to be answered with status and exactly body.
func wantHTTP(t *testing.T, port int, method, path string, status int, body string) {
	t.Helper()
	if s, b := httpDo(t, port, method, path); s != status || b != body {
		t.Errorf("%s %s on :%d = %d %q, want %d %q", method, path, port, s, b, status, body)
	}
}

// wsGreeting connects a real WebSocket client to path and returns the first
// message the server sends (a mock's on_connect.send), or the handshake
// error.
func wsGreeting(t *testing.T, port int, path string) (string, error) {
	t.Helper()
	d := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, resp, err := d.Dial(fmt.Sprintf("ws://127.0.0.1:%d%s", port, path), nil)
	if resp != nil && resp.Body != nil {
		resp.Body.Close() //nolint:errcheck,gosec // test
	}
	if err != nil {
		return "", err
	}
	defer conn.Close() //nolint:errcheck // test
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, msg, err := conn.ReadMessage()
	return string(msg), err
}

// e2eHTTP renders a protocols.http section on port with mocks written as
// "id METHOD /path body" (body may be a template and contain spaces), each
// optionally followed by extra YAML lines for the mock (indented 8 spaces).
func e2eHTTP(port int, mocks ...string) string {
	y := fmt.Sprintf("protocols:\n  http:\n    enabled: true\n    port: %d\n    mocks:\n", port)
	for _, m := range mocks {
		head, extra, _ := strings.Cut(m, "\n")
		f := strings.SplitN(head, " ", 4)
		y += fmt.Sprintf("      - id: %s\n        request: {method: %s, path: %q}\n        response: {status: 200, body: %s}\n", f[0], f[1], f[2], yamlQuote(f[3]))
		if extra != "" {
			y += extra + "\n"
		}
	}
	return y
}

// yamlQuote single-quotes s for YAML.
func yamlQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// packEntry renders one packs: entry line for name:tag plus extra keys
// ("port_offset: 5", "allow: [webhooks]").
func packEntry(nameTag string, extra ...string) string {
	y := "  - ref: HOST/" + nameTag + "\n"
	for _, e := range extra {
		y += "    " + e + "\n"
	}
	return y
}
