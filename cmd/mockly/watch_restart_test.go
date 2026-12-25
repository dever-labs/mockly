package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// restartBase is a config with a bit of everything a reload can and cannot
// apply; the tests below edit it one line at a time.
const restartBase = `mockly:
  ui: {enabled: false}
  api: {port: 9090}
scenarios:
  - id: s1
    name: outage
    patches: []
protocols:
  http:
    enabled: true
    port: 8080
    listeners:
      - name: side
        port: 8081
    mocks:
      - id: m1
        request: {method: GET, path: /m1}
        response: {status: 200, body: one}
  graphql:
    enabled: true
    port: 8082
    path: /graphql
    mocks: []
  redis:
    enabled: true
    port: 6379
    mocks:
      - id: r1
        command: GET
        key: k
        response: {type: string, value: one}
  smtp:
    enabled: true
    port: 2525
    rules:
      - {id: r1, from: "a@x", action: accept}
  ftp:
    enabled: true
    port: 2121
    passive_port_start: 30000
    files:
      - {id: f1, path: /a.txt, content: one}
  snmp:
    enabled: true
    port: 1161
    community: public
    traps: []
  imap:
    enabled: true
    port: 1143
    mailboxes: []
  memcached:
    enabled: false
    port: 11211
`

// TestReloadRefusedWhenItNeedsARestart is the regression test for edits a
// reload cannot apply being answered with "Config reloaded": a reload only
// hands each running server its new mocks, so TLS switched on, another FTP
// passive port range, another management API port and so on stayed as they
// were until a restart — which nothing said. It also holds the listen set
// to every protocol, not HTTP alone.
func TestReloadRefusedWhenItNeedsARestart(t *testing.T) {
	load := func(yaml string) *config.Config {
		t.Helper()
		cfg, err := testReload(t, writeFile(t, t.TempDir(), "mockly.yaml", yaml), false)
		if err != nil {
			t.Fatalf("%v\n%s", err, yaml)
		}
		return cfg.Config
	}
	running := load(restartBase)

	for _, tc := range []struct {
		name, old, new string
		want           string // "" if the reload can be applied
	}{
		// What Mockly listens on, for a protocol other than HTTP.
		{"redis port", "port: 6379", "port: 6380", "it changes what Mockly listens on (no longer used: redis on :6379; new: redis on :6380)"},
		{"redis disabled", "  redis:\n    enabled: true", "  redis:\n    enabled: false", "it changes what Mockly listens on (no longer used: redis on :6379)"},
		{"memcached enabled", "  memcached:\n    enabled: false", "  memcached:\n    enabled: true", "it changes what Mockly listens on (new: memcached on :11211)"},
		{"http port", "port: 8080", "port: 8088", "http on :8088"},
		{"http listener port", "port: 8081", "port: 8089", `new: http listener "side" on :8089`},

		// Settings that are only read at startup.
		{"http tls on", "    port: 8080\n", "    port: 8080\n    tls: {enabled: true}\n", "(changed: protocols.http.tls.enabled)"},
		{"listener tls on", "        port: 8081\n", "        port: 8081\n        tls: {enabled: true}\n", "(changed: protocols.http.listeners[side].tls.enabled)"},
		{"graphql tls on", "    path: /graphql\n", "    path: /graphql\n    tls: {enabled: true}\n", "(changed: protocols.graphql.tls.enabled)"},
		{"graphql path", "path: /graphql", "path: /gql", "(changed: protocols.graphql.path)"},
		{"ftp passive ports", "passive_port_start: 30000", "passive_port_start: 31000", "(changed: protocols.ftp.passive_port_start)"},
		{"ftp passive ports removed", "    passive_port_start: 30000\n", "", "(changed: protocols.ftp.passive_port_start)"},
		{"snmp community", "community: public", "community: private", "(changed: protocols.snmp.community)"},
		{"redis mode", "    port: 6379\n", "    port: 6379\n    mode: stateful\n", "(changed: protocols.redis.mode)"},
		{"api port", "api: {port: 9090}", "api: {port: 9099}", "(changed: mockly.api.port)"},
		{"api tls on", "api: {port: 9090}", "api: {port: 9090, tls: {enabled: true}}", "(changed: mockly.api.tls.enabled)"},
		{"api metrics on", "api: {port: 9090}", "api: {port: 9090, metrics: {enabled: true}}", "(changed: mockly.api.metrics.enabled)"},
		{"ui enabled", "ui: {enabled: false}", "ui: {enabled: true}", "(changed: mockly.ui.enabled)"},
		{"ui port", "ui: {enabled: false}", "ui: {enabled: false, port: 9191}", "(changed: mockly.ui.port)"},
		{"scenario edited", "name: outage", "name: slow", "(changed: scenarios)"},
		{"two settings", "passive_port_start: 30000\n", "passive_port_start: 31000\n    users: [{username: u, password: p}]\n", "(changed: protocols.ftp.passive_port_start, protocols.ftp.users)"},

		// What a reload does apply.
		{"nothing", "", "", ""},
		{"http mock", "body: one", "body: two", ""},
		{"http mock added", "    mocks:\n      - id: m1\n", "    mocks:\n      - id: m0\n        request: {method: GET, path: /m0}\n        response: {status: 200}\n      - id: m1\n", ""},
		{"redis mock", "value: one", "value: two", ""},
		{"smtp rule", "action: accept", "action: reject", ""},
		{"ftp file", "content: one", "content: two", ""},
		{"snmp trap", "traps: []", "traps: [{id: t1, oid: 1.3.6.1.4.1.1}]", ""},
		{"imap mailbox", "mailboxes: []", "mailboxes: [{name: INBOX}]", ""},
		// Not a change at all: tls left out and tls switched off.
		{"tls explicitly off", "    port: 8080\n", "    port: 8080\n    tls: {enabled: false}\n", ""},
		// A protocol that is off is not in use, whatever its settings.
		{"setting of a disabled protocol", "port: 11211", "port: 11212", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.old != "" && strings.Count(restartBase, tc.old) != 1 {
				t.Fatalf("%q occurs %d times in the base config", tc.old, strings.Count(restartBase, tc.old))
			}
			got := restartNeeded(running, load(strings.Replace(restartBase, tc.old, tc.new, 1)))
			if tc.want == "" && got != "" {
				t.Fatalf("restartNeeded = %q, want the reload to be applicable", got)
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("restartNeeded = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

// TestEveryProtocolHasAReloadableList pins appliedByReload to the reloaders
// in runServers: each protocol has exactly the lists a reload applies, and
// every other setting of it counts as needing a restart.
func TestEveryProtocolHasAReloadableList(t *testing.T) {
	want := map[string]string{
		"http": "openapi mocks", "websocket": "asyncapi mocks", "grpc": "services", "graphql": "mocks",
		"tcp": "mocks", "redis": "mocks", "smtp": "rules", "mqtt": "asyncapi mocks", "nats": "asyncapi mocks",
		"snmp": "mocks traps", "dns": "mocks", "amqp": "asyncapi mocks", "kafka": "asyncapi mocks", "ldap": "mocks",
		"imap": "mailboxes", "ftp": "files", "memcached": "mocks", "stomp": "mocks", "coap": "mocks", "sip": "mocks",
	}
	protocols := reflect.TypeFor[config.ProtocolsConfig]()
	for i := 0; i < protocols.NumField(); i++ {
		name := yamlName(protocols.Field(i))
		section := protocols.Field(i).Type.Elem()
		var applied []string
		for j := 0; j < section.NumField(); j++ {
			if field := yamlName(section.Field(j)); appliedByReload("protocols." + name + "." + field) {
				applied = append(applied, field)
			}
		}
		if got := strings.Join(applied, " "); got != want[name] {
			t.Errorf("protocols.%s: a reload is taken to apply %q, want %q (see the reloaders in runServers)", name, got, want[name])
		}
	}
}

// TestWatchRefusesAReloadThatNeedsARestart: the same through the watcher —
// refused, said so on stderr, and the next applicable edit still applied.
func TestWatchRefusesAReloadThatNeedsARestart(t *testing.T) {
	path := writeFile(t, t.TempDir(), "mockly.yaml", restartBase)
	w := startWatching(t, path, false)

	writeTestFile(t, path, strings.Replace(restartBase, "port: 6379", "port: 6380", 1))
	w.waitOutput(&w.stderr, "error: config reload not applied, keeping previous config: the change needs a restart, because it changes what Mockly listens on (no longer used: redis on :6379; new: redis on :6380)\n")

	writeTestFile(t, path, strings.Replace(restartBase, "passive_port_start: 30000", "passive_port_start: 31000", 1))
	w.waitOutput(&w.stderr, "error: config reload not applied, keeping previous config: the change needs a restart, because it changes settings that are only read at startup (changed: protocols.ftp.passive_port_start)\n")
	if n := w.settled(); n != 0 {
		t.Fatalf("%d reload(s) applied, want both refused", n)
	}
	if out := w.stdout.String(); strings.Contains(out, "Config reloaded") {
		t.Fatalf("stdout = %q, want no reload reported", out)
	}

	writeTestFile(t, path, strings.Replace(restartBase, "body: one", "body: two", 1))
	w.waitApplied(1, "an edit of a mock after refused reloads")
}
