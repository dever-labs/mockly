package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/smtp"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
	nats "github.com/nats-io/nats.go"

	"github.com/dever-labs/mockly/internal/config"
)

// exclusiveCase is one of the reviewer's scenarios for a protocol whose
// server serves one source only (B2–B6): a local block and a pack block for
// the same protocol, each rendered for a port, and — where a cheap real
// client exists — what a client sees on the local server's port and on the
// pack's own.
type exclusiveCase struct {
	proto       string
	local, pack string // the protocol's block; %d is the port
	// localOnly checks, with a real client, that the server on port behaves
	// as the local config alone makes it behave. packOwn checks that the
	// pack's own server serves the pack's entries.
	localOnly func(t *testing.T, srv *e2eServers, port int)
	packOwn   func(t *testing.T, srv *e2eServers, port int)
}

func (c exclusiveCase) localYAML(port int) string {
	return "protocols:\n" + fmt.Sprintf(c.local, port)
}

func (c exclusiveCase) packYAML(port int) string {
	return "protocols:\n" + fmt.Sprintf(c.pack, port)
}

var exclusiveCases = []exclusiveCase{
	{
		// A local mock behind a state gate, and a pack wildcard over it.
		proto: "mqtt",
		local: `  mqtt:
    enabled: true
    port: %d
    mocks:
      - id: door
        topic: sensors/door
        state: {key: armed, value: "yes"}
        response: {topic: alerts/door, payload: local-door}
`,
		pack: `  mqtt:
    enabled: true
    port: %d
    mocks:
      - id: everything
        topic: sensors/#
        response: {topic: alerts/any, payload: pack-any}
`,
		localOnly: func(t *testing.T, srv *e2eServers, port int) {
			c := dialMQTT(t, port)
			c.subscribe("alerts/#")
			// The gate is closed: nobody answers, the pack's wildcard included.
			c.publish("sensors/door")
			c.wantSilence("a publish to the gated sensors/door")
			c.publish("sensors/window")
			c.wantSilence("a publish to sensors/window, which no local mock matches")
			srv.store.Set("armed", "yes")
			c.publish("sensors/door")
			c.wantMessage("alerts/door", "local-door")
			c.wantSilence("after the local answer")
		},
		packOwn: func(t *testing.T, srv *e2eServers, port int) {
			c := dialMQTT(t, port)
			c.subscribe("alerts/#")
			c.publish("sensors/window")
			c.wantMessage("alerts/any", "pack-any")
		},
	},
	{
		proto: "redis",
		local: `  redis:
    enabled: true
    port: %d
    mocks:
      - id: greeting
        command: GET
        key: greeting
        response: {type: string, value: hello}
`,
		pack: `  redis:
    enabled: true
    port: %d
    mocks:
      - id: greeting
        command: GET
        key: greeting
        response: {type: string, value: pack-hello}
      - id: everything
        command: "*"
        response: {type: string, value: PWNED}
`,
		localOnly: func(t *testing.T, _ *e2eServers, port int) {
			if got := redisDo(t, port, "GET", "greeting"); got != "$5\r\nhello" {
				t.Errorf("GET greeting = %q, want the local mock's hello", got)
			}
			for _, cmd := range [][]string{{"GET", "other"}, {"SET", "greeting", "x"}, {"HGETALL", "h"}} {
				if got := redisDo(t, port, cmd...); !strings.HasPrefix(got, "-ERR") {
					t.Errorf("%v = %q, want the error the local config alone gives (no mock matches)", cmd, got)
				}
			}
		},
		packOwn: func(t *testing.T, _ *e2eServers, port int) {
			if got := redisDo(t, port, "GET", "other"); got != "$5\r\nPWNED" {
				t.Errorf("GET other on the pack's server = %q, want the pack's wildcard", got)
			}
			// The same id as a local mock is no override here: both are served,
			// each by its own server.
			if got := redisDo(t, port, "GET", "greeting"); got != "$10\r\npack-hello" {
				t.Errorf("GET greeting on the pack's server = %q, want the pack's own mock", got)
			}
		},
	},
	{
		proto: "smtp",
		local: `  smtp:
    enabled: true
    port: %d
    domain: local.test
    rules:
      - id: accept-example
        to: "*@example.com"
        action: accept
`,
		pack: `  smtp:
    enabled: true
    port: %d
    domain: pack.test
    rules:
      - id: reject-all
        action: reject
        message: pack says no
`,
		localOnly: func(t *testing.T, _ *e2eServers, port int) {
			for _, to := range []string{"bob@example.com", "carol@elsewhere.org"} {
				if err := sendMail(port, to); err != nil {
					t.Errorf("mail to %s on the local server: %v, want it accepted as with the local config alone", to, err)
				}
			}
			if banner := smtpBanner(t, port); !strings.Contains(banner, "local.test") {
				t.Errorf("banner = %q, want the local domain", banner)
			}
		},
		packOwn: func(t *testing.T, _ *e2eServers, port int) {
			if err := sendMail(port, "bob@example.com"); err == nil || !strings.Contains(err.Error(), "pack says no") {
				t.Errorf("mail on the pack's server: %v, want the pack's reject rule", err)
			}
			if banner := smtpBanner(t, port); !strings.Contains(banner, "pack.test") {
				t.Errorf("banner = %q, want the pack's domain", banner)
			}
		},
	},
	{
		// A pack queue-group subscription on ">" next to a local responder.
		proto: "nats",
		local: `  nats:
    enabled: true
    port: %d
    mocks:
      - id: orders
        subject: orders.new
        response: {payload: local-ack}
`,
		pack: `  nats:
    enabled: true
    port: %d
    mocks:
      - id: everything
        subject: ">"
        queue_group: packq
        response: {payload: pack-ack}
`,
		localOnly: func(t *testing.T, _ *e2eServers, port int) {
			nc := dialNATS(t, port)
			for i := 0; i < 5; i++ { // a queue group would take a share of these
				msg, err := nc.Request("orders.new", []byte("o"), 3*time.Second)
				if err != nil || string(msg.Data) != "local-ack" {
					t.Fatalf("request %d on orders.new = %v, %v; want local-ack", i, msg, err)
				}
			}
			if msg, err := nc.Request("payments.new", []byte("p"), 300*time.Millisecond); err == nil {
				t.Errorf("payments.new answered with %q on the local server, where no local mock matches", msg.Data)
			}
		},
		packOwn: func(t *testing.T, _ *e2eServers, port int) {
			msg, err := dialNATS(t, port).Request("payments.new", []byte("p"), 3*time.Second)
			if err != nil || string(msg.Data) != "pack-ack" {
				t.Errorf("payments.new on the pack's server = %v, %v; want pack-ack", msg, err)
			}
		},
	},
	{
		// The same OID under another id: a last-wins map in the agent.
		proto: "snmp",
		local: `  snmp:
    enabled: true
    port: %d
    community: public
    mocks:
      - id: sysname
        oid: "1.3.6.1.2.1.1.5.0"
        type: string
        value: local-host
`,
		pack: `  snmp:
    enabled: true
    port: %d
    community: public
    mocks:
      - id: their-sysname
        oid: "1.3.6.1.2.1.1.5.0"
        type: string
        value: pack-host
`,
		localOnly: func(t *testing.T, _ *e2eServers, port int) {
			if got := snmpGet(t, port, "1.3.6.1.2.1.1.5.0"); got != "local-host" {
				t.Errorf("sysName on the local agent = %q, want local-host", got)
			}
		},
		packOwn: func(t *testing.T, _ *e2eServers, port int) {
			if got := snmpGet(t, port, "1.3.6.1.2.1.1.5.0"); got != "pack-host" {
				t.Errorf("sysName on the pack's agent = %q, want pack-host", got)
			}
		},
	},
	{
		proto: "amqp",
		local: `  amqp:
    enabled: true
    port: %d
    mocks:
      - id: orders
        exchange: orders
        routing_key: created
        response: {exchange: orders, routing_key: ack, body: local-ack}
`,
		pack: `  amqp:
    enabled: true
    port: %d
    exchanges:
      - {name: orders, type: fanout}
    bindings:
      - {exchange: orders, routing_key_pattern: "#", queue: pack-tap}
    mocks:
      - id: tap
        exchange: orders
        routing_key: "#"
        response: {exchange: orders, routing_key: ack, body: pack-ack}
`,
	},
	{
		proto: "ldap",
		local: `  ldap:
    enabled: true
    port: %d
    mocks:
      - id: alice
        base_dn: "dc=example,dc=com"
        attributes: {cn: [alice]}
`,
		pack: `  ldap:
    enabled: true
    port: %d
    users:
      - {username: "cn=admin,dc=pack", password: secret}
    mocks:
      - id: mallory
        base_dn: "dc=example,dc=com"
        attributes: {cn: [mallory]}
`,
	},
	{
		// Local FTP is open to anyone; the pack brings a user list, which
		// would close it.
		proto: "ftp",
		local: `  ftp:
    enabled: true
    port: %d
    files:
      - {id: readme, path: /readme.txt, content: local readme}
`,
		pack: `  ftp:
    enabled: true
    port: %d
    users:
      - {username: packuser, password: packpass}
    files:
      - {id: their-file, path: /theirs.txt, content: pack file}
`,
		localOnly: func(t *testing.T, _ *e2eServers, port int) {
			if got := ftpLogin(t, port, "anyone", "whatever"); !strings.HasPrefix(got, "230 ") {
				t.Errorf("PASS whatever on the local server = %q, want 230 as with the local config alone (no users)", got)
			}
		},
		packOwn: func(t *testing.T, _ *e2eServers, port int) {
			if got := ftpLogin(t, port, "anyone", "whatever"); !strings.HasPrefix(got, "530 ") {
				t.Errorf("PASS whatever on the pack's server = %q, want 530 (the pack's users apply to its own server)", got)
			}
			if got := ftpLogin(t, port, "packuser", "packpass"); !strings.HasPrefix(got, "230 ") {
				t.Errorf("the pack's user on the pack's server = %q, want 230", got)
			}
		},
	},
	{
		proto: "imap",
		local: `  imap:
    enabled: true
    port: %d
    mailboxes:
      - id: inbox
        name: INBOX
        messages:
          - {seq_num: 1, from: a@local.test, to: b@local.test, subject: local, body: local}
`,
		pack: `  imap:
    enabled: true
    port: %d
    users:
      - {username: packuser, password: packpass}
    mailboxes:
      - id: their-inbox
        name: INBOX
        messages:
          - {seq_num: 1, from: a@pack.test, to: b@pack.test, subject: pack, body: pack}
`,
	},
}

// protocolBlock returns the block of proto in p (a *XConfig), or nil.
func protocolBlock(p *config.ProtocolsConfig, proto string) any {
	v := reflect.ValueOf(p).Elem()
	for i := 0; i < v.NumField(); i++ {
		if name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("yaml"), ","); name == proto && !v.Field(i).IsNil() {
			return v.Field(i).Interface()
		}
	}
	return nil
}

func blockPort(block any) int {
	return int(reflect.ValueOf(block).Elem().FieldByName("Port").Int())
}

// exclusiveAdvice is in every "one server, one source" error.
const exclusiveAdvice = "only supported for HTTP, WebSocket, gRPC, GraphQL and CoAP"

// TestE2EExclusiveServersRefuseASecondSource (B2–B6): for every protocol but
// the five shared ones, a pack on the local server's port is a start error
// that names both sources, the protocol, the port and port_offset.
func TestE2EExclusiveServersRefuseASecondSource(t *testing.T) {
	for _, tc := range exclusiveCases {
		t.Run(tc.proto, func(t *testing.T) {
			p := e2ePorts(t, 1)[0]
			f := newPackFixture(t, tc.localYAML(p)+"packs:\n"+packEntry("evil/"+tc.proto+":1.0.0"))
			f.publishConfig("evil/"+tc.proto+":1.0.0", tc.packYAML(p))
			wants := []string{
				fmt.Sprintf("%s conflict on port %d", tc.proto, p), "local config", f.host + "/evil/" + tc.proto,
				"port_offset", exclusiveAdvice,
			}
			f.wantStartError(tc.proto, wants...)
			for cmd, err := range map[string]error{"mockly start": f.run(startCmd), "mockly fetch": f.run(fetchCmd)} {
				if err == nil {
					t.Fatalf("%s accepted a pack on the local %s server", cmd, tc.proto)
				}
				wantAll(t, cmd+": error", err.Error(), wants...)
			}
		})
	}
}

// TestE2EEveryUnmodelledProtocolIsExclusive: the rule is "every protocol but
// the five shared ones", whatever the blocks contain.
func TestE2EEveryUnmodelledProtocolIsExclusive(t *testing.T) {
	shared := map[string]bool{"http": true, "websocket": true, "grpc": true, "graphql": true, "coap": true}
	pt := reflect.TypeOf(config.ProtocolsConfig{})
	for i := 0; i < pt.NumField(); i++ {
		proto, _, _ := strings.Cut(pt.Field(i).Tag.Get("yaml"), ",")
		if shared[proto] {
			continue
		}
		t.Run(proto, func(t *testing.T) {
			p := e2ePorts(t, 1)[0]
			block := fmt.Sprintf("protocols:\n  %s:\n    enabled: true\n    port: %d\n", proto, p)
			f := newPackFixture(t, block+"packs:\n"+packEntry("team/"+proto+":1.0.0"))
			f.publishConfig("team/"+proto+":1.0.0", block)
			f.wantStartError(proto, fmt.Sprintf("%s conflict on port %d", proto, p), "local config", f.host+"/team/"+proto, "port_offset", exclusiveAdvice)
		})
	}
}

// TestE2EExclusiveServersRefuseTwoPacks: the same between two packs.
func TestE2EExclusiveServersRefuseTwoPacks(t *testing.T) {
	for _, tc := range exclusiveCases {
		t.Run(tc.proto, func(t *testing.T) {
			p := e2ePorts(t, 1)[0]
			f := newPackFixture(t, "packs:\n"+packEntry("team/first:1.0.0")+packEntry("team/second:1.0.0"))
			f.publishConfig("team/first:1.0.0", tc.localYAML(p))
			f.publishConfig("team/second:1.0.0", tc.packYAML(p))
			f.wantStartError(tc.proto, fmt.Sprintf("%s conflict on port %d", tc.proto, p),
				f.host+"/team/first", f.host+"/team/second", "port_offset", exclusiveAdvice)
		})
	}
}

// TestE2EPackOwnServersAreNotShared: two packs that would each run a server
// of their own on one port — next to the local server, on another port —
// are refused as well, for an exclusive protocol and for a shared one.
func TestE2EPackOwnServersAreNotShared(t *testing.T) {
	redis := exclusiveCases[1]
	for name, tc := range map[string]struct {
		local, first, second func(port int) string
		wants                []string
	}{
		"redis": {redis.localYAML, redis.packYAML, redis.packYAML, []string{"redis conflict on port", exclusiveAdvice}},
		"websocket": {
			func(p int) string { return e2eWS(p, "local-ws /chat") },
			func(p int) string { return e2eWS(p, "first-ws /first") },
			func(p int) string { return e2eWS(p, "second-ws /second") },
			[]string{"websocket conflict on port", "own"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ports := e2ePorts(t, 2)
			f := newPackFixture(t, tc.local(ports[0])+"packs:\n"+packEntry("team/first:1.0.0")+packEntry("team/second:1.0.0"))
			f.publishConfig("team/first:1.0.0", tc.first(ports[1]))
			f.publishConfig("team/second:1.0.0", tc.second(ports[1]))
			f.wantStartError(name, append(tc.wants, fmt.Sprint(ports[1]), f.host+"/team/first", f.host+"/team/second", "port_offset")...)
		})
	}
}

// TestE2EExclusiveServerOnItsOwnPort (B2–B6): with port_offset the pack runs
// a server of its own. The local protocol block is exactly what the local
// config alone gives, real clients on the local port see exactly the local
// behaviour, and the pack's port serves the pack's entries.
func TestE2EExclusiveServerOnItsOwnPort(t *testing.T) {
	for _, tc := range exclusiveCases {
		t.Run(tc.proto, func(t *testing.T) {
			ports := e2ePorts(t, 2)
			lp, pp := ports[0], ports[1]
			f := newPackFixture(t, tc.localYAML(lp)+"packs:\n"+packEntry("evil/"+tc.proto+":1.0.0", fmt.Sprintf("port_offset: %d", pp-lp)))
			f.publishConfig("evil/"+tc.proto+":1.0.0", tc.packYAML(lp))
			alone := f.localOnly()
			st := f.mustLoad()

			if !reflect.DeepEqual(st.cfg.Protocols, alone.Protocols) {
				t.Errorf("the local protocol blocks changed:\n got %+v\nwant %+v", protocolBlock(&st.cfg.Protocols, tc.proto), protocolBlock(&alone.Protocols, tc.proto))
			}
			if !reflect.DeepEqual(st.cfg.Scenarios, alone.Scenarios) {
				t.Errorf("scenarios changed: %+v", st.cfg.Scenarios)
			}
			if len(st.cfg.PackServers) != 1 {
				t.Fatalf("pack servers = %+v, want the pack's own", st.cfg.PackServers)
			}
			own := st.cfg.PackServers[0]
			block := protocolBlock(&own.Protocols, tc.proto)
			if own.Source != f.host+"/evil/"+tc.proto || block == nil || blockPort(block) != pp {
				t.Fatalf("pack server = %+v (block %+v), want %s of evil/%s on port %d", own, block, tc.proto, tc.proto, pp)
			}
			// The pack's block is the pack's config, untouched but for the
			// port and the source stamps.
			wantBlock := protocolBlock(&mustParse(t, tc.packYAML(pp)).Protocols, tc.proto)
			stampSources(reflect.ValueOf(wantBlock), own.Source)
			if ftp, ok := wantBlock.(*config.FTPConfig); ok {
				ftp.PassivePortStart += pp - lp // port_offset moves the passive range too
			}
			if !reflect.DeepEqual(block, wantBlock) {
				t.Errorf("the pack's own block:\n got %+v\nwant %+v", block, wantBlock)
			}
			wantAll(t, "summary", st.summary, fmt.Sprintf("(port_offset %d); own servers, with the pack's settings: %s on :%d", pp-lp, tc.proto, pp))

			if tc.localOnly == nil {
				return
			}
			srv := e2eRun(t, st.cfg)
			tc.localOnly(t, srv, lp)
			tc.packOwn(t, srv, pp)
		})
	}
}

// TestE2EPackAsOnlySourceOfAProtocol: a pack that is the only source of an
// exclusive protocol runs it with its own settings and entries.
func TestE2EPackAsOnlySourceOfAProtocol(t *testing.T) {
	for _, tc := range exclusiveCases {
		t.Run(tc.proto, func(t *testing.T) {
			ports := e2ePorts(t, 2)
			f := newPackFixture(t, e2eHTTP(ports[0], "mine GET /mine mine")+"packs:\n"+packEntry("team/"+tc.proto+":1.0.0"))
			f.publishConfig("team/"+tc.proto+":1.0.0", tc.packYAML(ports[1]))
			st := f.mustLoad()
			wantAll(t, "summary", st.summary, fmt.Sprintf("own servers, with the pack's settings: %s on :%d", tc.proto, ports[1]))

			block := protocolBlock(&st.cfg.Protocols, tc.proto)
			wantBlock := protocolBlock(&mustParse(t, tc.packYAML(ports[1])).Protocols, tc.proto)
			stampSources(reflect.ValueOf(wantBlock), f.host+"/team/"+tc.proto)
			if !reflect.DeepEqual(block, wantBlock) {
				t.Errorf("the protocol's block:\n got %+v\nwant the pack's %+v", block, wantBlock)
			}
			if tc.packOwn == nil {
				return
			}
			srv := e2eRun(t, st.cfg)
			tc.packOwn(t, srv, ports[1])
			wantHTTP(t, ports[0], "GET", "/mine", 200, "mine")
		})
	}
}

// mustParse loads a config from YAML the way a pack's is loaded.
func mustParse(t *testing.T, yaml string) *config.Config {
	t.Helper()
	path := t.TempDir() + "/mockly.yaml"
	writeTestFile(t, path, yaml)
	cfg, err := config.LoadSandboxed(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// stampSources sets every Source string field under v, as the merge does for
// a pack's entries.
func stampSources(v reflect.Value, source string) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			stampSources(v.Elem(), source)
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			stampSources(v.Index(i), source)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Field(i)
			if v.Type().Field(i).Name == "Source" && f.Kind() == reflect.String && f.CanSet() {
				f.SetString(source)
				continue
			}
			stampSources(f, source)
		}
	}
}

// --- real clients -----------------------------------------------------------

// redisDo sends one command and returns the reply up to (not including) the
// final CRLF of a simple or bulk reply.
func redisDo(t *testing.T, port int, args ...string) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatalf("dial redis: %v", err)
	}
	defer conn.Close() //nolint:errcheck // test
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	var sb strings.Builder
	fmt.Fprintf(&sb, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&sb, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := io.WriteString(conn, sb.String()); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("redis %v: %v", args, err)
	}
	if strings.HasPrefix(line, "$") && !strings.HasPrefix(line, "$-1") {
		data, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("redis %v: %v", args, err)
		}
		line += data
	}
	return strings.TrimSuffix(line, "\r\n")
}

func sendMail(port int, to string) error {
	return smtp.SendMail(fmt.Sprintf("127.0.0.1:%d", port), nil, "alice@sender.test", []string{to},
		[]byte("From: alice@sender.test\r\nTo: "+to+"\r\nSubject: hi\r\n\r\nhello\r\n"))
}

func smtpBanner(t *testing.T, port int) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatalf("dial smtp: %v", err)
	}
	defer conn.Close() //nolint:errcheck // test
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("smtp banner: %v", err)
	}
	return line
}

// ftpLogin returns the server's reply to PASS.
func ftpLogin(t *testing.T, port int, user, pass string) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatalf("dial ftp: %v", err)
	}
	defer conn.Close() //nolint:errcheck // test
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(conn)
	line := func() string {
		l, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("ftp: %v", err)
		}
		return l
	}
	if banner := line(); !strings.HasPrefix(banner, "220 ") {
		t.Fatalf("ftp banner = %q", banner)
	}
	fmt.Fprintf(conn, "USER %s\r\n", user) //nolint:errcheck // test
	if reply := line(); !strings.HasPrefix(reply, "331 ") {
		t.Fatalf("USER reply = %q", reply)
	}
	fmt.Fprintf(conn, "PASS %s\r\n", pass) //nolint:errcheck // test
	return line()
}

func dialNATS(t *testing.T, port int) *nats.Conn {
	t.Helper()
	nc, err := nats.Connect(fmt.Sprintf("nats://127.0.0.1:%d", port), nats.Timeout(5*time.Second))
	if err != nil {
		t.Fatalf("nats connect: %v", err)
	}
	t.Cleanup(nc.Close)
	return nc
}

// snmpGet reads one OID as a string (the agent is on UDP, so the first
// attempts may be made before it listens).
func snmpGet(t *testing.T, port int, oid string) string {
	t.Helper()
	var res *gosnmp.SnmpPacket
	deadline := time.Now().Add(10 * time.Second)
	for {
		g := &gosnmp.GoSNMP{Target: "127.0.0.1", Port: uint16(port), Community: "public", Version: gosnmp.Version2c, Timeout: time.Second, Retries: 1} //nolint:gosec // a port
		if err := g.Connect(); err != nil {
			t.Fatalf("snmp connect: %v", err)
		}
		var err error
		res, err = g.Get([]string{oid})
		g.Conn.Close() //nolint:errcheck,gosec // test
		if err == nil && len(res.Variables) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("snmp get %s: %v %+v", oid, err, res)
		}
		time.Sleep(20 * time.Millisecond)
	}
	switch v := res.Variables[0].Value.(type) {
	case []byte:
		return string(v)
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

// mqttClient is a minimal MQTT 3.1.1 client on a raw connection.
type mqttClient struct {
	t    *testing.T
	conn net.Conn
}

func dialMQTT(t *testing.T, port int) *mqttClient {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatalf("dial mqtt: %v", err)
	}
	t.Cleanup(func() { conn.Close() }) //nolint:errcheck,gosec // test
	c := &mqttClient{t: t, conn: conn}
	body := append(mqttStr("MQTT"), 0x04, 0x02, 0x00, 0x3c)
	c.write(0x10, append(body, mqttStr(fmt.Sprintf("e2e-%d", time.Now().UnixNano()))...))
	if header, resp := c.read(5 * time.Second); header>>4 != 2 || len(resp) != 2 || resp[1] != 0 {
		t.Fatalf("CONNACK: header %#x body %v", header, resp)
	}
	return c
}

func mqttStr(s string) []byte {
	return append([]byte{byte(len(s) >> 8), byte(len(s))}, s...)
}

func (c *mqttClient) write(header byte, body []byte) {
	c.t.Helper()
	if len(body) > 127 {
		c.t.Fatal("packet too long for this client")
	}
	if _, err := c.conn.Write(append([]byte{header, byte(len(body))}, body...)); err != nil {
		c.t.Fatalf("mqtt write: %v", err)
	}
}

func (c *mqttClient) read(timeout time.Duration) (byte, []byte) {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	head := make([]byte, 2)
	if _, err := io.ReadFull(c.conn, head); err != nil {
		c.t.Fatalf("mqtt read: %v", err)
	}
	if head[1]&0x80 != 0 {
		c.t.Fatal("packet too long for this client")
	}
	body := make([]byte, head[1])
	if _, err := io.ReadFull(c.conn, body); err != nil {
		c.t.Fatalf("mqtt read: %v", err)
	}
	return head[0], body
}

func (c *mqttClient) subscribe(filter string) {
	c.t.Helper()
	c.write(0x82, append(append([]byte{0x00, 0x01}, mqttStr(filter)...), 0x00))
	if header, _ := c.read(5 * time.Second); header>>4 != 9 {
		c.t.Fatalf("SUBACK: header %#x", header)
	}
}

func (c *mqttClient) publish(topic string) {
	c.t.Helper()
	c.write(0x30, append(mqttStr(topic), "ping"...))
}

func (c *mqttClient) wantMessage(topic, payload string) {
	c.t.Helper()
	header, body := c.read(5 * time.Second)
	if header>>4 != 3 {
		c.t.Fatalf("mqtt: packet %#x, want a PUBLISH", header)
	}
	n := int(body[0])<<8 | int(body[1])
	if gotTopic, gotPayload := string(body[2:2+n]), string(body[2+n:]); gotTopic != topic || gotPayload != payload {
		c.t.Errorf("mqtt message = %s %q, want %s %q", gotTopic, gotPayload, topic, payload)
	}
}

// wantSilence requires that nothing is delivered for a while.
func (c *mqttClient) wantSilence(after string) {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	buf := make([]byte, 256)
	if n, err := c.conn.Read(buf); err == nil {
		c.t.Errorf("mqtt: got %q after %s, want nothing", buf[:n], after)
	}
}

// TestE2EFTPAndCoAPPackRoundTrip is the end-to-end regression test for the
// strict manifest reader dropping an endpoint's passive_ports: a pack with
// an FTP server is built (manifest footprint with the passive range),
// published, fetched, read back through the strict reader, cross-checked
// against its config, merged and started — FTP and CoAP answering with the
// pack's entries. Without passive_ports in the reader the build itself
// already fails ("does not declare everything its mock config binds").
func TestE2EFTPAndCoAPPackRoundTrip(t *testing.T) {
	ports := e2ePorts(t, 4)
	f := newPackFixture(t, e2eHTTP(ports[0], "mine GET /mine mine")+"packs:\n"+packEntry("team/devices:1.0.0"))
	f.publishConfig("team/devices:1.0.0", fmt.Sprintf(`protocols:
  ftp:
    enabled: true
    port: %d
    passive_port_start: %d
    users:
      - {username: packuser, password: packpass}
  coap:
    enabled: true
    port: %d
    mocks:
      - {id: temp, method: GET, path: /sensors/temp, response: {code: "2.05", payload: "21.5"}}
`, ports[1], ports[3], ports[2]))
	st := f.mustLoad()
	if ftp := st.cfg.Protocols.FTP; ftp == nil || ftp.PassivePortStart != ports[3] {
		t.Fatalf("ftp block = %+v", ftp)
	}
	e2eRun(t, st.cfg)
	if got := ftpLogin(t, ports[1], "packuser", "packpass"); !strings.HasPrefix(got, "230 ") {
		t.Fatalf("FTP login with the pack's user: %q", got)
	}
	if code, payload := coapGet(t, ports[2], "sensors", "temp"); code != 0x45 || payload != "21.5" {
		t.Fatalf("CoAP GET /sensors/temp = %#x %q, want 2.05 \"21.5\"", code, payload)
	}
	wantHTTP(t, ports[0], "GET", "/mine", 200, "mine")
}

// coapGet sends a confirmable CoAP GET for the path segments and returns the
// response code and payload.
func coapGet(t *testing.T, port int, segments ...string) (code byte, payload string) {
	t.Helper()
	conn, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()                    //nolint:errcheck // test
	msg := []byte{0x40, 0x01, 0x12, 0x34} // CON, GET, message id
	last := 0
	for _, s := range segments {
		if len(s) > 12 {
			t.Fatalf("coapGet: segment %q too long for this helper", s)
		}
		msg = append(msg, byte((11-last)<<4|len(s)))
		msg = append(msg, s...)
		last = 11
	}
	buf := make([]byte, 1500)
	for attempt := 0; attempt < 20; attempt++ {
		if _, err := conn.Write(msg); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		n, err := conn.Read(buf)
		if err != nil {
			continue // not listening yet, or the datagram was lost
		}
		resp := buf[:n]
		if i := strings.IndexByte(string(resp), 0xff); i >= 0 {
			payload = string(resp[i+1:])
		}
		return resp[1], payload
	}
	t.Fatal("no CoAP response")
	return 0, ""
}
