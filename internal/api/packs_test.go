package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/api"
	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/amqpserver"
	"github.com/dever-labs/mockly/internal/protocols/kafkaserver"
	"github.com/dever-labs/mockly/internal/protocols/mqttserver"
	"github.com/dever-labs/mockly/internal/protocols/natsserver"
	"github.com/dever-labs/mockly/internal/protocols/smtpserver"
	"github.com/dever-labs/mockly/internal/protocols/stompserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// The pack every pack entry of these tests comes from, and its ?pack= form.
const (
	testPack  = "reg.example/acme/pay"
	testPackQ = "?pack=reg.example%2Facme%2Fpay"
)

// packAPI is an API server with a stub for every protocol.
type packAPI struct {
	base      string
	srv       *api.Server
	cfg       *config.Config
	store     *state.Store
	scenarios *scenarios.Store
	log       *logger.Logger

	http      *stubHTTP
	ws        *stubWS
	grpc      *stubGRPC
	graphql   *stubGraphQL
	tcp       *stubTCP
	redis     *stubRedis
	smtp      *stubSMTP
	mqtt      *stubMQTT
	nats      *stubNATS
	snmp      *stubSNMP
	dns       *stubDNS
	amqp      *stubAMQP
	kafka     *stubKafka
	ldap      *stubLDAP
	imap      *stubIMAP
	ftp       *stubFTP
	memcached *stubMemcached
	stomp     *stubSTOMP
	coap      *stubCoAP
	sip       *stubSIP
}

// startPackAPI starts an API server over cfg (which may be nil) and the
// given scenarios. The protocol stubs start empty: a test fills them.
func startPackAPI(t *testing.T, cfg *config.Config, initial []config.Scenario) *packAPI {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	if cfg == nil {
		cfg = &config.Config{}
	}
	cfg.Mockly.API.Port = port

	a := &packAPI{
		base:      fmt.Sprintf("http://127.0.0.1:%d", port),
		cfg:       cfg,
		store:     state.New(),
		scenarios: scenarios.New(initial),
		log:       logger.New(100),
		http:      &stubHTTP{},
		ws:        &stubWS{},
		grpc:      &stubGRPC{},
		graphql:   &stubGraphQL{},
		tcp:       &stubTCP{},
		redis:     &stubRedis{},
		smtp:      &stubSMTP{inbox: smtpserver.NewInbox(50)},
		mqtt:      &stubMQTT{ms: mqttserver.NewMessageStore(50)},
		nats:      &stubNATS{ms: natsserver.NewMessageStore(50)},
		snmp:      &stubSNMP{},
		dns:       &stubDNS{},
		amqp:      &stubAMQP{ms: amqpserver.NewMessageStore(50)},
		kafka:     &stubKafka{ms: kafkaserver.NewMessageStore(50)},
		ldap:      &stubLDAP{},
		imap:      &stubIMAP{},
		ftp:       &stubFTP{},
		memcached: &stubMemcached{},
		stomp:     &stubSTOMP{ms: stompserver.NewMessageStore(50)},
		coap:      &stubCoAP{},
		sip:       &stubSIP{},
	}
	srv := api.New(cfg, a.store, a.scenarios, a.log, nil,
		a.http, a.ws, a.grpc, a.graphql, a.tcp, a.redis, a.smtp, a.mqtt, a.nats, a.snmp,
		a.dns, a.amqp, a.kafka, a.ldap, a.imap, a.ftp, a.memcached, a.stomp, a.coap, a.sip)

	a.srv = srv

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.Start(ctx) //nolint:errcheck
	waitForHTTP(t, a.base+"/api/protocols", 2*time.Second)
	return a
}

// call sends a request with an optional JSON body and returns the status
// and the response body.
func (a *packAPI) call(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, a.base+path, rd)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// want sends a request and fails the test unless it is answered with the
// given status and a body containing every one of the given strings.
func (a *packAPI) want(t *testing.T, method, path, body string, status int, contains ...string) string {
	t.Helper()
	got, out := a.call(t, method, path, body)
	if got != status {
		t.Fatalf("%s %s %s: status %d, want %d (body: %s)", method, path, body, got, status, out)
	}
	for _, c := range contains {
		if !strings.Contains(out, c) {
			t.Fatalf("%s %s: body %s does not contain %q", method, path, out, c)
		}
	}
	return out
}

// mockCase is one protocol's mock endpoints over one stub list.
type mockCase struct {
	name    string
	route   string        // "/api/mocks/http"
	noun    string        // as in the read-only message
	seed    func()        // puts [local "loc", pack "pk"] in the stub
	entries func() string // the stub's list as "id@source id@source"
	patch   bool          // has a PATCH endpoint
	post    bool          // has only GET and POST (SNMP traps)
}

func caseOf[T any](name, route, noun string, list *[]T, mk func(id, source string) T, key func(T) (string, string)) mockCase {
	return mockCase{
		name: name, route: route, noun: noun,
		seed: func() { *list = []T{mk("loc", ""), mk("pk", testPack)} },
		entries: func() string {
			var out []string
			for _, m := range *list {
				id, source := key(m)
				out = append(out, id+"@"+source)
			}
			return strings.Join(out, " ")
		},
	}
}

func (a *packAPI) mockCases() []mockCase {
	httpCase := caseOf("http", "/api/mocks/http", "mock", &a.http.mocks,
		func(id, src string) config.HTTPMock {
			return config.HTTPMock{ID: id, Source: src, Request: config.HTTPRequest{Method: "GET", Path: "/" + id}}
		},
		func(m config.HTTPMock) (string, string) { return m.ID, m.Source })
	httpCase.patch = true
	wsCase := caseOf("websocket", "/api/mocks/websocket", "mock", &a.ws.mocks,
		func(id, src string) config.WebSocketMock { return config.WebSocketMock{ID: id, Source: src} },
		func(m config.WebSocketMock) (string, string) { return m.ID, m.Source })
	wsCase.patch = true
	grpcCase := caseOf("grpc", "/api/mocks/grpc", "mock", &a.grpc.mocks,
		func(id, src string) config.GRPCMock { return config.GRPCMock{ID: id, Source: src} },
		func(m config.GRPCMock) (string, string) { return m.ID, m.Source })
	grpcCase.patch = true
	trapCase := caseOf("snmp traps", "/api/snmp/traps", "trap", &a.snmp.traps,
		func(id, src string) config.SNMPTrap { return config.SNMPTrap{ID: id, Source: src} },
		func(m config.SNMPTrap) (string, string) { return m.ID, m.Source })
	trapCase.post = true
	return []mockCase{
		httpCase, wsCase, grpcCase, trapCase,
		caseOf("graphql", "/api/mocks/graphql", "mock", &a.graphql.mocks,
			func(id, src string) config.GraphQLMock { return config.GraphQLMock{ID: id, Source: src} },
			func(m config.GraphQLMock) (string, string) { return m.ID, m.Source }),
		caseOf("tcp", "/api/mocks/tcp", "mock", &a.tcp.mocks,
			func(id, src string) config.TCPMock { return config.TCPMock{ID: id, Source: src} },
			func(m config.TCPMock) (string, string) { return m.ID, m.Source }),
		caseOf("redis", "/api/mocks/redis", "mock", &a.redis.mocks,
			func(id, src string) config.RedisMock { return config.RedisMock{ID: id, Source: src} },
			func(m config.RedisMock) (string, string) { return m.ID, m.Source }),
		caseOf("smtp", "/api/mocks/smtp", "rule", &a.smtp.rules,
			func(id, src string) config.SMTPRule { return config.SMTPRule{ID: id, Source: src} },
			func(m config.SMTPRule) (string, string) { return m.ID, m.Source }),
		caseOf("mqtt", "/api/mocks/mqtt", "mock", &a.mqtt.mocks,
			func(id, src string) config.MQTTMock { return config.MQTTMock{ID: id, Source: src} },
			func(m config.MQTTMock) (string, string) { return m.ID, m.Source }),
		caseOf("nats", "/api/mocks/nats", "mock", &a.nats.mocks,
			func(id, src string) config.NATSMock { return config.NATSMock{ID: id, Source: src} },
			func(m config.NATSMock) (string, string) { return m.ID, m.Source }),
		caseOf("snmp", "/api/mocks/snmp", "mock", &a.snmp.mocks,
			func(id, src string) config.SNMPMock { return config.SNMPMock{ID: id, Source: src} },
			func(m config.SNMPMock) (string, string) { return m.ID, m.Source }),
		caseOf("dns", "/api/mocks/dns", "mock", &a.dns.mocks,
			func(id, src string) config.DNSMock { return config.DNSMock{ID: id, Source: src} },
			func(m config.DNSMock) (string, string) { return m.ID, m.Source }),
		caseOf("amqp", "/api/mocks/amqp", "mock", &a.amqp.mocks,
			func(id, src string) config.AMQPMock { return config.AMQPMock{ID: id, Source: src} },
			func(m config.AMQPMock) (string, string) { return m.ID, m.Source }),
		caseOf("kafka", "/api/mocks/kafka", "mock", &a.kafka.mocks,
			func(id, src string) config.KafkaMock { return config.KafkaMock{ID: id, Source: src} },
			func(m config.KafkaMock) (string, string) { return m.ID, m.Source }),
		caseOf("ldap", "/api/mocks/ldap", "mock", &a.ldap.mocks,
			func(id, src string) config.LDAPMock { return config.LDAPMock{ID: id, Source: src} },
			func(m config.LDAPMock) (string, string) { return m.ID, m.Source }),
		caseOf("imap", "/api/mocks/imap", "mailbox", &a.imap.mailboxes,
			func(id, src string) config.IMAPMailbox { return config.IMAPMailbox{ID: id, Source: src} },
			func(m config.IMAPMailbox) (string, string) { return m.ID, m.Source }),
		caseOf("ftp", "/api/mocks/ftp", "file", &a.ftp.files,
			func(id, src string) config.FTPFile { return config.FTPFile{ID: id, Source: src} },
			func(m config.FTPFile) (string, string) { return m.ID, m.Source }),
		caseOf("memcached", "/api/mocks/memcached", "mock", &a.memcached.mocks,
			func(id, src string) config.MemcachedMock { return config.MemcachedMock{ID: id, Source: src} },
			func(m config.MemcachedMock) (string, string) { return m.ID, m.Source }),
		caseOf("stomp", "/api/mocks/stomp", "mock", &a.stomp.mocks,
			func(id, src string) config.STOMPMock { return config.STOMPMock{ID: id, Source: src} },
			func(m config.STOMPMock) (string, string) { return m.ID, m.Source }),
		caseOf("coap", "/api/mocks/coap", "mock", &a.coap.mocks,
			func(id, src string) config.CoAPMock {
				return config.CoAPMock{ID: id, Source: src, Method: "GET", Path: "/" + id}
			},
			func(m config.CoAPMock) (string, string) { return m.ID, m.Source }),
		caseOf("sip", "/api/mocks/sip", "mock", &a.sip.mocks,
			func(id, src string) config.SIPMock { return config.SIPMock{ID: id, Source: src} },
			func(m config.SIPMock) (string, string) { return m.ID, m.Source }),
	}
}

// A pack's entry is read-only on every protocol: it cannot be updated,
// patched, deleted or shadowed by a new entry with its id, and every such
// attempt is a 409 that names the pack and leaves the list as it was.
func TestAPI_PackEntriesAreReadOnly(t *testing.T) {
	a := startPackAPI(t, nil, nil)
	for _, c := range a.mockCases() {
		t.Run(c.name, func(t *testing.T) {
			c.seed()
			const untouched = "loc@ pk@" + testPack
			readOnly := fmt.Sprintf(`%s \"pk\" comes from pack %s and is read-only`, c.noun, testPack)

			// The pack entry is listed, with its source.
			var listed []map[string]interface{}
			if err := json.Unmarshal([]byte(a.want(t, "GET", c.route, "", 200)), &listed); err != nil {
				t.Fatal(err)
			}
			if len(listed) != 2 || listed[1]["source"] != testPack {
				t.Fatalf("list = %v, want the pack entry with its source", listed)
			}
			if _, has := listed[0]["source"]; has {
				t.Fatalf("local entry is listed with a source: %v", listed[0])
			}

			a.want(t, "POST", c.route, `{"id":"pk"}`, 409, readOnly, `"pack":"`+testPack+`"`)
			if !c.post {
				a.want(t, "PUT", c.route+"/pk", `{"id":"pk"}`, 409, readOnly)
				a.want(t, "DELETE", c.route+"/pk", "", 409, readOnly)
			}
			if c.patch {
				a.want(t, "PATCH", c.route+"/pk", `{}`, 409, readOnly)
			}
			if got := c.entries(); got != untouched {
				t.Fatalf("after the refused requests the list is %q, want %q", got, untouched)
			}
		})
	}
}

// No client can choose an entry's source: a body that sets one is a 400 on
// every protocol and every write, so nothing created through the API passes
// for a pack's entry or becomes read-only.
func TestAPI_SourceCannotBeSet(t *testing.T) {
	a := startPackAPI(t, nil, nil)
	for _, c := range a.mockCases() {
		t.Run(c.name, func(t *testing.T) {
			c.seed()
			const untouched = "loc@ pk@" + testPack
			forged := `{"id":"new","source":"` + testPack + `"}`
			a.want(t, "POST", c.route, forged, 400, "source", "cannot be set")
			if !c.post {
				a.want(t, "PUT", c.route+"/loc", forged, 400, "source", "cannot be set")
			}
			if c.patch {
				a.want(t, "PATCH", c.route+"/loc", `{"source":"`+testPack+`"}`, 400, "source", "cannot be set")
			}
			if got := c.entries(); got != untouched {
				t.Fatalf("after the refused requests the list is %q, want %q", got, untouched)
			}
			// An empty source is what a local entry has: accepted.
			a.want(t, "POST", c.route, `{"id":"plain","source":""}`, 201)
		})
	}
}

// Writes go to the local entries only, and the list keeps its order: the
// local entries, then the packs'.
func TestAPI_LocalWritesKeepPackEntries(t *testing.T) {
	a := startPackAPI(t, nil, nil)
	for _, c := range a.mockCases() {
		t.Run(c.name, func(t *testing.T) {
			c.seed()
			a.want(t, "POST", c.route, `{"id":"new"}`, 201)
			if got, want := c.entries(), "loc@ new@ pk@"+testPack; got != want {
				t.Fatalf("after POST the list is %q, want %q (a new entry goes with the local ones, before the packs')", got, want)
			}
			if c.post {
				return
			}
			a.want(t, "PUT", c.route+"/loc", `{"id":"loc"}`, 200)
			if c.patch {
				a.want(t, "PATCH", c.route+"/loc", `{}`, 200)
			}
			a.want(t, "DELETE", c.route+"/new", "", 200)
			a.want(t, "DELETE", c.route+"/loc", "", 200)
			if got, want := c.entries(), "pk@"+testPack; got != want {
				t.Fatalf("after deleting the local entries the list is %q, want %q", got, want)
			}
			a.want(t, "DELETE", c.route+"/loc", "", 404)
			a.want(t, "PUT", c.route+"/nope", `{}`, 404)
		})
	}
}

// Where a local entry and a pack's share an id (the local config overrides
// by id; two sources may also simply coincide), the by-id endpoints mean the
// local one and never touch the pack's.
func TestAPI_LocalEntryWithAPackIDIsTheOneAddressed(t *testing.T) {
	a := startPackAPI(t, nil, nil)
	a.http.mocks = []config.HTTPMock{
		{ID: "x", Request: config.HTTPRequest{Method: "GET", Path: "/local"}},
		{ID: "x", Source: testPack, Request: config.HTTPRequest{Method: "GET", Path: "/pack", PathPrefix: "/pay"}},
	}
	a.want(t, "PUT", "/api/mocks/http/x", `{"request":{"method":"GET","path":"/changed"}}`, 200)
	a.want(t, "PATCH", "/api/mocks/http/x", `{"status":418}`, 200)
	a.want(t, "POST", "/api/mocks/http", `{"id":"x","request":{"method":"GET","path":"/upserted"}}`, 201)
	if len(a.http.mocks) != 2 || a.http.mocks[0].Request.Path != "/upserted" {
		t.Fatalf("mocks = %+v, want the local x upserted", a.http.mocks)
	}
	pack := a.http.mocks[1]
	if pack.Source != testPack || pack.Request.Path != "/pack" || pack.Request.PathPrefix != "/pay" || pack.Response.Status != 0 {
		t.Fatalf("the pack's x was changed: %+v", pack)
	}
	a.want(t, "DELETE", "/api/mocks/http/x", "", 200)
	if len(a.http.mocks) != 1 || a.http.mocks[0].Source != testPack {
		t.Fatalf("mocks = %+v, want only the pack's x left", a.http.mocks)
	}
	a.want(t, "DELETE", "/api/mocks/http/x", "", 409)
}

// path_prefix is where a pack is mounted, applied by the merge only: no
// client can set it, on create or update, for HTTP or CoAP — neither to
// move a mock under a prefix nor (the reported bug) by leaving it out of a
// PUT of a pack's mock, which is refused altogether.
func TestAPI_PathPrefixCannotBeSetOrDropped(t *testing.T) {
	a := startPackAPI(t, nil, nil)
	a.http.mocks = []config.HTTPMock{
		{ID: "loc", Request: config.HTTPRequest{Method: "GET", Path: "/a"}},
		{ID: "pk", Source: testPack, Request: config.HTTPRequest{Method: "GET", Path: "/charge", PathPrefix: "/pay"}},
	}
	a.coap.mocks = []config.CoAPMock{
		{ID: "loc", Method: "GET", Path: "/a"},
		{ID: "pk", Source: testPack, Method: "GET", Path: "/temp", PathPrefix: "/pay"},
	}

	for _, prefix := range []string{"/pay", "/../admin", "re:.*", "x"} {
		body := fmt.Sprintf(`{"id":"n","request":{"method":"GET","path":"/a","path_prefix":%q}}`, prefix)
		a.want(t, "POST", "/api/mocks/http", body, 400, "request.path_prefix", "cannot be set through the API")
		a.want(t, "PUT", "/api/mocks/http/loc", body, 400, "request.path_prefix")
		cbody := fmt.Sprintf(`{"id":"n","method":"GET","path":"/a","path_prefix":%q}`, prefix)
		a.want(t, "POST", "/api/mocks/coap", cbody, 400, "path_prefix", "cannot be set through the API")
		a.want(t, "PUT", "/api/mocks/coap/loc", cbody, 400, "path_prefix")
	}

	// The reported bug: a PUT of the pack's mock without the field used to
	// move it to the root path.
	a.want(t, "PUT", "/api/mocks/http/pk", `{"request":{"method":"GET","path":"/charge"}}`, 409)
	a.want(t, "POST", "/api/mocks/http", `{"id":"pk","request":{"method":"GET","path":"/charge"}}`, 409)
	a.want(t, "PUT", "/api/mocks/coap/pk", `{"method":"GET","path":"/temp"}`, 409)
	a.want(t, "POST", "/api/mocks/coap", `{"id":"pk","method":"GET","path":"/temp"}`, 409)

	if m := a.http.mocks; len(m) != 2 || m[1].Request.PathPrefix != "/pay" || m[1].Request.Path != "/charge" || m[0].Request.PathPrefix != "" {
		t.Fatalf("http mocks changed: %+v", m)
	}
	if m := a.coap.mocks; len(m) != 2 || m[1].PathPrefix != "/pay" || m[1].Path != "/temp" || m[0].PathPrefix != "" {
		t.Fatalf("coap mocks changed: %+v", m)
	}
}

// Responses say where an HTTP or CoAP mock effectively answers, computed in
// one place (DisplayPath); the prefix itself is exposed read-only.
func TestAPI_EffectivePath(t *testing.T) {
	a := startPackAPI(t, nil, nil)
	a.http.mocks = []config.HTTPMock{
		{ID: "loc", Request: config.HTTPRequest{Method: "GET", Path: "/users/{id}"}},
		{ID: "all", Source: testPack, Request: config.HTTPRequest{Method: "GET", Path: "*", PathPrefix: "/pay"}},
		{ID: "sub", Source: testPack, Request: config.HTTPRequest{Method: "GET", Path: "/charge", PathPrefix: "/pay"}},
		{ID: "rex", Source: testPack, Request: config.HTTPRequest{Method: "GET", PathRegex: "^/v[0-9]+$", PathPrefix: "/pay"}},
	}
	a.coap.mocks = []config.CoAPMock{
		{ID: "loc", Method: "GET", Path: "/temp"},
		{ID: "all", Source: testPack, Method: "GET", Path: "*", PathPrefix: "/pay"},
	}
	type listed struct {
		ID            string `json:"id"`
		Source        string `json:"source"`
		EffectivePath string `json:"effective_path"`
		PathPrefix    string `json:"path_prefix"`
		Request       struct {
			Path       string `json:"path"`
			PathPrefix string `json:"path_prefix"`
		} `json:"request"`
	}
	var got []listed
	if err := json.Unmarshal([]byte(a.want(t, "GET", "/api/mocks/http", "", 200)), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"loc": "/users/{id}", "all": "/pay/*", "sub": "/pay/charge", "rex": "/pay + re:^/v[0-9]+$"}
	if len(got) != len(want) {
		t.Fatalf("listed %d http mocks, want %d", len(got), len(want))
	}
	for _, m := range got {
		if m.EffectivePath != want[m.ID] {
			t.Errorf("http mock %q: effective_path %q, want %q", m.ID, m.EffectivePath, want[m.ID])
		}
		if m.ID != "loc" && (m.Request.PathPrefix != "/pay" || m.Source != testPack) {
			t.Errorf("http mock %q: path_prefix %q source %q, want them exposed", m.ID, m.Request.PathPrefix, m.Source)
		}
	}
	got = nil
	if err := json.Unmarshal([]byte(a.want(t, "GET", "/api/mocks/coap", "", 200)), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].EffectivePath != "/temp" || got[1].EffectivePath != "/pay/*" || got[1].PathPrefix != "/pay" {
		t.Fatalf("coap mocks listed as %+v", got)
	}

	// Created and updated mocks are answered in the same form.
	a.want(t, "POST", "/api/mocks/http", `{"id":"n","request":{"method":"GET","path":"/n"}}`, 201, `"effective_path":"/n"`)
	a.want(t, "PUT", "/api/mocks/http/n", `{"request":{"method":"GET","path_regex":"^/n$"}}`, 200, `"effective_path":"re:^/n$"`)
	a.want(t, "PATCH", "/api/mocks/http/n", `{"status":201}`, 200, `"effective_path":"re:^/n$"`)
	a.want(t, "POST", "/api/mocks/coap", `{"id":"n","method":"GET","path":"/n"}`, 201, `"effective_path":"/n"`)
}

// What a GET returns for a local mock can be sent back as it is: the
// read-only effective_path is accepted while it still describes the mock
// that is sent, and refused when it does not (a client that changed it
// believes it moved the mock).
func TestAPI_EffectivePathRoundTrip(t *testing.T) {
	a := startPackAPI(t, nil, nil)
	a.http.mocks = []config.HTTPMock{{ID: "loc", Request: config.HTTPRequest{Method: "GET", Path: "/users/{id}"}, Response: config.HTTPResponse{Status: 200}}}
	a.coap.mocks = []config.CoAPMock{{ID: "loc", Method: "GET", Path: "/temp"}}

	for _, route := range []string{"/api/mocks/http", "/api/mocks/coap"} {
		var list []json.RawMessage
		if err := json.Unmarshal([]byte(a.want(t, "GET", route, "", 200)), &list); err != nil || len(list) != 1 {
			t.Fatalf("GET %s: %v %v", route, list, err)
		}
		if !strings.Contains(string(list[0]), `"effective_path"`) {
			t.Fatalf("GET %s: no effective_path in %s", route, list[0])
		}
		a.want(t, "PUT", route+"/loc", string(list[0]), 200)
		a.want(t, "POST", route, string(list[0]), 201)
	}
	if got := a.http.mocks[0].Request.Path; got != "/users/{id}" {
		t.Fatalf("round trip changed the path to %q", got)
	}

	a.want(t, "PUT", "/api/mocks/http/loc", `{"request":{"method":"GET","path":"/a"},"effective_path":"/b"}`, 400, "effective_path", "read-only")
	a.want(t, "POST", "/api/mocks/http", `{"id":"z","request":{"method":"GET","path":"/a"},"effective_path":"/pay/a"}`, 400, "effective_path")
	a.want(t, "PUT", "/api/mocks/coap/loc", `{"method":"GET","path":"/a","effective_path":"/b"}`, 400, "effective_path")
	if got := a.http.mocks[0].Request.Path; got != "/users/{id}" {
		t.Fatalf("a refused PUT changed the path to %q", got)
	}
}

// POST /api/reset puts back the loaded config exactly as it was merged: the
// pack entries with their source and path prefix, after the local ones.
func TestAPI_ResetRestoresPackEntries(t *testing.T) {
	cfg := &config.Config{}
	cfg.Protocols.HTTP = &config.HTTPConfig{Mocks: []config.HTTPMock{
		{ID: "loc", Request: config.HTTPRequest{Method: "GET", Path: "/a"}, Response: config.HTTPResponse{Status: 200, Headers: map[string]string{"X-A": "1"}}},
		{ID: "pk", Source: testPack, Request: config.HTTPRequest{Method: "GET", Path: "/charge", PathPrefix: "/pay"}},
	}}
	cfg.Protocols.GRPC = &config.GRPCConfig{Services: []config.GRPCService{
		{Mocks: []config.GRPCMock{{ID: "loc"}}},
		{Mocks: []config.GRPCMock{{ID: "pk", Source: testPack}}},
	}}
	cfg.Protocols.CoAP = &config.CoAPConfig{Mocks: []config.CoAPMock{
		{ID: "loc", Method: "GET", Path: "/a"},
		{ID: "pk", Source: testPack, Method: "GET", Path: "/temp", PathPrefix: "/pay"},
	}}
	cfg.Protocols.SMTP = &config.SMTPConfig{Rules: []config.SMTPRule{{ID: "loc"}, {ID: "pk", Source: testPack}}}
	snapshot, _ := json.Marshal(cfg.Protocols)

	a := startPackAPI(t, cfg, []config.Scenario{{ID: "slow", Source: testPack}})
	a.want(t, "POST", "/api/reset", "", 200)
	wantHTTP, wantGRPC, wantCoAP, wantSMTP := cfg.Protocols.HTTP.Mocks, []config.GRPCMock{{ID: "loc"}, {ID: "pk", Source: testPack}}, cfg.Protocols.CoAP.Mocks, cfg.Protocols.SMTP.Rules
	check := func(when string) {
		t.Helper()
		if !reflect.DeepEqual(a.http.mocks, wantHTTP) {
			t.Fatalf("%s: http mocks = %+v, want %+v", when, a.http.mocks, wantHTTP)
		}
		if !reflect.DeepEqual(a.grpc.mocks, wantGRPC) {
			t.Fatalf("%s: grpc mocks = %+v, want %+v", when, a.grpc.mocks, wantGRPC)
		}
		if !reflect.DeepEqual(a.coap.mocks, wantCoAP) {
			t.Fatalf("%s: coap mocks = %+v, want %+v", when, a.coap.mocks, wantCoAP)
		}
		if !reflect.DeepEqual(a.smtp.rules, wantSMTP) {
			t.Fatalf("%s: smtp rules = %+v, want %+v", when, a.smtp.rules, wantSMTP)
		}
	}
	check("after the first reset")

	// Change everything the API lets a client change, and some pack state.
	a.want(t, "PUT", "/api/mocks/http/loc", `{"request":{"method":"POST","path":"/changed"}}`, 200)
	a.want(t, "PATCH", "/api/mocks/http/loc", `{"status":500,"headers":{"X-A":"2","X-B":"3"}}`, 200)
	a.want(t, "POST", "/api/mocks/http", `{"id":"extra","request":{"method":"GET","path":"/extra"}}`, 201)
	a.want(t, "DELETE", "/api/mocks/grpc/loc", "", 200)
	a.want(t, "DELETE", "/api/mocks/coap/loc", "", 200)
	a.want(t, "POST", "/api/mocks/smtp", `{"id":"extra"}`, 201)
	a.want(t, "POST", "/api/state"+testPackQ, `{"k":"v"}`, 200)
	a.want(t, "POST", "/api/scenarios/slow/activate"+testPackQ, "", 200)

	a.want(t, "POST", "/api/reset", "", 200)
	check("after changes and a reset")
	if after, _ := json.Marshal(cfg.Protocols); string(after) != string(snapshot) {
		t.Fatalf("the loaded config itself was changed through the API:\n was %s\n now %s", snapshot, after)
	}
	if got := a.store.Namespace(testPack).All(); len(got) != 0 {
		t.Fatalf("pack state after reset = %v, want none", got)
	}
	if got := a.scenarios.ActiveIDs(); len(got) != 0 {
		t.Fatalf("active scenarios after reset = %v, want none", got)
	}
}

// Scenarios: the id endpoints address the local scenario, or a pack's with
// ?pack=; a pack's scenario can be read, activated and deactivated but not
// replaced or deleted; what a client creates is always local.
func TestAPI_PackScenarios(t *testing.T) {
	a := startPackAPI(t, nil, []config.Scenario{
		{ID: "slow", Name: "local slow"},
		{ID: "slow", Source: testPack, Name: "pack slow"},
		{ID: "down", Source: testPack, Name: "pack down"},
	})

	// The list carries every scenario, a pack's with its source.
	var all []config.Scenario
	if err := json.Unmarshal([]byte(a.want(t, "GET", "/api/scenarios", "", 200)), &all); err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].Source != "" || all[1].Source != testPack || all[2].Source != testPack {
		t.Fatalf("GET /api/scenarios = %+v", all)
	}

	// Addressing.
	a.want(t, "GET", "/api/scenarios/slow", "", 200, "local slow")
	a.want(t, "GET", "/api/scenarios/slow"+testPackQ, "", 200, "pack slow", `"source":"`+testPack+`"`)
	a.want(t, "GET", "/api/scenarios/down", "", 404, "?pack=", testPack)
	a.want(t, "GET", "/api/scenarios/nope", "", 404, "scenario not found")
	a.want(t, "GET", "/api/scenarios/nope"+testPackQ, "", 404, "not found in pack "+testPack)
	a.want(t, "GET", "/api/scenarios/slow?pack=reg.example%2Fother%2Fpack", "", 404, "no pack", "is loaded")

	// Activation, with and without ?pack=.
	a.want(t, "POST", "/api/scenarios/down/activate", "", 404, "?pack=")
	if got := a.scenarios.ActiveIDs(); len(got) != 0 {
		t.Fatalf("active = %v after a refused activation", got)
	}
	a.want(t, "POST", "/api/scenarios/down/activate"+testPackQ, "", 200, `"activated":"down"`, `"pack":"`+testPack+`"`, `"`+testPack+`/down"`)
	a.want(t, "POST", "/api/scenarios/slow/activate"+testPackQ, "", 200)
	if got, want := strings.Join(a.scenarios.ActiveIDs(), " "), testPack+"/down "+testPack+"/slow"; got != want {
		t.Fatalf("active = %q, want %q (the local slow is not active)", got, want)
	}
	a.want(t, "POST", "/api/scenarios/slow/activate", "", 200)
	var active struct {
		Active []string `json:"active"`
	}
	if err := json.Unmarshal([]byte(a.want(t, "GET", "/api/scenarios/active", "", 200)), &active); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(active.Active, " "), "slow "+testPack+"/down "+testPack+"/slow"; got != want {
		t.Fatalf("GET /api/scenarios/active: active = %q, want %q", got, want)
	}
	a.want(t, "DELETE", "/api/scenarios/slow/activate", "", 200)
	a.want(t, "DELETE", "/api/scenarios/down/activate", "", 404, "?pack=")
	a.want(t, "DELETE", "/api/scenarios/down/activate"+testPackQ, "", 200, `"deactivated":"down"`)
	a.want(t, "POST", "/api/scenarios/slow/deactivate"+testPackQ, "", 200)
	if got := a.scenarios.ActiveIDs(); len(got) != 0 {
		t.Fatalf("active = %v, want none", got)
	}

	// Read-only.
	readOnly := `scenario \"slow\" comes from pack ` + testPack + ` and is read-only`
	a.want(t, "PUT", "/api/scenarios/slow"+testPackQ, `{"name":"mine"}`, 409, readOnly)
	a.want(t, "DELETE", "/api/scenarios/slow"+testPackQ, "", 409, readOnly)
	a.want(t, "PUT", "/api/scenarios/down", `{"name":"mine"}`, 404, "?pack=")
	a.want(t, "DELETE", "/api/scenarios/down", "", 404, "?pack=")
	a.want(t, "POST", "/api/scenarios"+testPackQ, `{"id":"new"}`, 400, "cannot be created in a pack")
	if sc, _ := a.scenarios.GetFrom(testPack, "slow"); sc.Name != "pack slow" {
		t.Fatalf("the pack's scenario was changed: %+v", sc)
	}
	if _, ok := a.scenarios.GetFrom(testPack, "down"); !ok {
		t.Fatal("the pack's scenario was deleted")
	}

	// No client sets a source; what is created or updated is local.
	a.want(t, "POST", "/api/scenarios", `{"id":"forged","source":"`+testPack+`"}`, 400, "source", "cannot be set")
	a.want(t, "PUT", "/api/scenarios/slow", `{"name":"x","source":"`+testPack+`"}`, 400, "source", "cannot be set")
	if _, ok := a.scenarios.GetFrom(testPack, "forged"); ok {
		t.Fatal("a scenario was created in the pack")
	}
	a.want(t, "POST", "/api/scenarios", `{"id":"down","name":"my down"}`, 201)
	a.want(t, "PUT", "/api/scenarios/slow", `{"name":"my slow"}`, 200)
	if sc, _ := a.scenarios.Get("down"); sc.Name != "my down" || sc.Source != "" {
		t.Fatalf("created scenario = %+v, want a local one", sc)
	}
	if sc, _ := a.scenarios.GetFrom(testPack, "down"); sc.Name != "pack down" {
		t.Fatalf("creating a local scenario changed the pack's: %+v", sc)
	}
	a.want(t, "DELETE", "/api/scenarios/slow", "", 200)
	if _, ok := a.scenarios.GetFrom(testPack, "slow"); !ok {
		t.Fatal("deleting the local scenario deleted the pack's")
	}
}

// State: the endpoints work on the local state unless ?pack= names a loaded
// pack, whose namespace they then work on; an unknown pack is a 404 and
// creates nothing.
func TestAPI_PackState(t *testing.T) {
	a := startPackAPI(t, nil, nil)
	a.http.mocks = []config.HTTPMock{{ID: "pk", Source: testPack}}

	a.want(t, "GET", "/api/state/namespaces", "", 200, `{"namespaces":["`+testPack+`"]}`)

	a.want(t, "POST", "/api/state", `{"k":"local","only-local":"1"}`, 200)
	a.want(t, "POST", "/api/state"+testPackQ, `{"k":"pack","pre:a":"1","pre:b":"2"}`, 200, `"k":"pack"`)
	if v, _ := a.store.Get("k"); v != "local" {
		t.Fatalf("local k = %q, want local", v)
	}
	if v, _ := a.store.Namespace(testPack).Get("k"); v != "pack" {
		t.Fatalf("pack k = %q, want pack", v)
	}

	var got map[string]string
	if err := json.Unmarshal([]byte(a.want(t, "GET", "/api/state", "", 200)), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]string{"k": "local", "only-local": "1"}) {
		t.Fatalf("GET /api/state = %v, want the local state only", got)
	}
	got = nil
	if err := json.Unmarshal([]byte(a.want(t, "GET", "/api/state"+testPackQ, "", 200)), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]string{"k": "pack", "pre:a": "1", "pre:b": "2"}) {
		t.Fatalf("GET /api/state?pack= = %v, want the pack's state only", got)
	}

	a.want(t, "DELETE", "/api/state/k"+testPackQ, "", 200)
	if _, ok := a.store.Namespace(testPack).Get("k"); ok {
		t.Fatal("DELETE /api/state/k?pack= left the pack's key")
	}
	if v, _ := a.store.Get("k"); v != "local" {
		t.Fatal("DELETE /api/state/k?pack= deleted the local key")
	}
	a.want(t, "DELETE", "/api/state"+testPackQ+"&prefix=pre:", "", 200)
	if left := a.store.Namespace(testPack).All(); len(left) != 0 {
		t.Fatalf("pack state after the prefix reset = %v", left)
	}
	if len(a.store.All()) != 2 {
		t.Fatalf("local state = %v, want it untouched", a.store.All())
	}
	a.want(t, "DELETE", "/api/state/k", "", 200)
	if _, ok := a.store.Get("k"); ok {
		t.Fatal("DELETE /api/state/k left the local key")
	}

	// An unknown pack: 404 on every state endpoint, and no namespace made.
	const unknown = "?pack=" + "reg.example%2Fno%2Fsuch"
	a.want(t, "GET", "/api/state"+unknown, "", 404, "no pack", "reg.example/no/such", testPack)
	a.want(t, "POST", "/api/state"+unknown, `{"k":"v"}`, 404)
	a.want(t, "DELETE", "/api/state/k"+unknown, "", 404)
	a.want(t, "DELETE", "/api/state"+unknown, "", 404)
	if got := a.store.Namespaces(); len(got) != 1 || got[0] != testPack {
		t.Fatalf("namespaces = %v, want only %s", got, testPack)
	}

	// A pack is known by its scenarios and by an existing namespace too.
	b := startPackAPI(t, nil, []config.Scenario{{ID: "s", Source: "reg.example/b/scen"}})
	b.store.Namespace("reg.example/c/state").Set("x", "y")
	b.want(t, "GET", "/api/state/namespaces", "", 200, `{"namespaces":["reg.example/b/scen","reg.example/c/state"]}`)
	b.want(t, "GET", "/api/state?pack="+url.QueryEscape("reg.example/c/state"), "", 200, `"x":"y"`)
	b.want(t, "GET", "/api/state?pack="+url.QueryEscape("reg.example/b/scen"), "", 200)

	// Without packs the list is empty, not null.
	c := startPackAPI(t, nil, nil)
	c.want(t, "GET", "/api/state/namespaces", "", 200, `{"namespaces":[]}`)
}

// Call counts are kept per source: ?pack= reads a pack's mock's count, and
// without it the local mock's with that id.
func TestAPI_PackCallCounts(t *testing.T) {
	a := startPackAPI(t, nil, nil)
	a.http.mocks = []config.HTTPMock{{ID: "x"}, {ID: "x", Source: testPack}}
	a.http.callCounts = map[string]int64{"x": 2, testPack + "\x00x": 7}

	a.want(t, "GET", "/api/calls/http/x", "", 200, `"count":2`)
	a.want(t, "GET", "/api/calls/http/x"+testPackQ, "", 200, `"count":7`, `"pack":"`+testPack+`"`)
	a.want(t, "GET", "/api/calls/http/x?pack=reg.example%2Fno%2Fsuch", "", 404, "no pack")
}

// The body of a mock response is the mock's own JSON plus effective_path,
// whatever the mock's fields are.
func TestAPI_MockResponseKeepsEveryField(t *testing.T) {
	a := startPackAPI(t, nil, nil)
	a.http.mocks = []config.HTTPMock{{
		ID:       "loc",
		Request:  config.HTTPRequest{Method: "GET", Path: "/a", Headers: map[string]string{"X": "y"}},
		Response: config.HTTPResponse{Status: 201, Body: config.NewHTTPBodyLiteral(`{"a":"}"}`)},
	}}
	var listed, plain []map[string]interface{}
	if err := json.Unmarshal([]byte(a.want(t, "GET", "/api/mocks/http", "", 200)), &listed); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(a.http.mocks)
	if err := json.Unmarshal(bytes.TrimSpace(raw), &plain); err != nil {
		t.Fatal(err)
	}
	plain[0]["effective_path"] = "/a"
	if !reflect.DeepEqual(listed, plain) {
		t.Fatalf("listed %v, want %v", listed, plain)
	}
}

// TestAPI_RequestLogIsAddressedPerSource is the regression test for the
// request log, the wait endpoint, the clearing of one mock's calls and the
// stream push/close by mock_id going by the mock's id alone. A local mock
// and a pack's (one served on a port of the pack's own: port_offset) can
// share an id, and the log is shared by every HTTP server: ?matched_id=
// listed both, a wait for the local mock returned on the pack's calls, and
// DELETE /api/calls/http/{id} reset every mock's count. Each is now the
// local mock's, or with ?pack= that pack's — as the counts, state and
// scenarios already were.
func TestAPI_RequestLogIsAddressedPerSource(t *testing.T) {
	a := startPackAPI(t, &config.Config{PackServers: []config.PackServer{{Source: testPack}}}, nil)
	a.http.mocks = []config.HTTPMock{{ID: "x"}}
	a.http.callCounts = map[string]int64{"x": 1, "y": 4, testPack + "\x00x": 2}
	a.log.Log(logger.Entry{Protocol: "http", Path: "/local", MatchedID: "x"})
	a.log.Log(logger.Entry{Protocol: "http", Path: "/pack-1", MatchedID: "x", MatchedSource: testPack})
	a.log.Log(logger.Entry{Protocol: "http", Path: "/pack-2", MatchedID: "x", MatchedSource: testPack})

	count := func(path string) int {
		t.Helper()
		var c struct{ Count int }
		if err := json.Unmarshal([]byte(a.want(t, "GET", path, "", 200)), &c); err != nil {
			t.Fatal(err)
		}
		return c.Count
	}
	if n := count("/api/logs/count?matched_id=x"); n != 1 {
		t.Errorf("local mock x: %d logged calls, want 1", n)
	}
	if n := count("/api/logs/count?matched_id=x&pack=" + url.QueryEscape(testPack)); n != 2 {
		t.Errorf("pack mock x: %d logged calls, want 2", n)
	}
	if n := count("/api/logs/count"); n != 3 {
		t.Errorf("unfiltered: %d entries, want all 3", n)
	}
	body := a.want(t, "GET", "/api/logs?matched_id=x", "", 200)
	if !strings.Contains(body, "/local") || strings.Contains(body, "/pack-") {
		t.Errorf("GET /api/logs?matched_id=x = %s, want the local call only", body)
	}
	body = a.want(t, "GET", "/api/calls/http/x"+testPackQ, "", 200, `"count":2`)
	if strings.Contains(body, "/local") || !strings.Contains(body, "/pack-2") {
		t.Errorf("GET /api/calls/http/x?pack= = %s, want the pack's calls only", body)
	}
	a.want(t, "GET", "/api/logs?matched_id=x&pack=reg.example%2Fno%2Fsuch", "", 404, "no pack")

	// A wait for the local mock is not satisfied by the pack's calls.
	a.want(t, "POST", "/api/calls/http/x/wait", `{"count":2,"timeout":"100ms"}`, 408, `"got":1`)
	a.want(t, "POST", "/api/calls/http/x/wait"+testPackQ, `{"count":2,"timeout":"1s"}`, 200, `"count":2`, `"pack":"`+testPack+`"`)

	// Clearing the pack's mock leaves the local one's calls and every
	// other count alone.
	a.want(t, "DELETE", "/api/calls/http/x"+testPackQ, "", 200)
	if n := count("/api/logs/count?matched_id=x"); n != 1 {
		t.Errorf("after clearing the pack's x: local x has %d logged calls, want 1", n)
	}
	if n := count("/api/logs/count?matched_id=x&pack=" + url.QueryEscape(testPack)); n != 0 {
		t.Errorf("after clearing the pack's x: it has %d logged calls, want 0", n)
	}
	if want := map[string]int64{"x": 1, "y": 4}; !reflect.DeepEqual(a.http.callCounts, want) {
		t.Errorf("call counts after clearing the pack's x = %v, want %v", a.http.callCounts, want)
	}

	// Streams: mock_id is the local mock's, or with ?pack= the pack's.
	a.want(t, "POST", "/api/streams/push", `{"protocol":"http","mock_id":"x","data":"d"}`, 200)
	a.want(t, "POST", "/api/streams/push"+testPackQ, `{"protocol":"http","mock_id":"x","data":"d"}`, 200)
	a.want(t, "POST", "/api/streams/close"+testPackQ, `{"protocol":"http","mock_id":"x"}`, 200)
	if p := a.http.pushes; len(p) != 2 || p[0].source != "" || p[1].source != testPack {
		t.Errorf("pushes = %+v, want the local mock's, then the pack's", p)
	}
	if c := a.http.closes; len(c) != 1 || c[0].source != testPack {
		t.Errorf("closes = %+v, want the pack's", c)
	}
	a.want(t, "POST", "/api/streams/push?pack=reg.example%2Fno%2Fsuch", `{"protocol":"http","mock_id":"x","data":"d"}`, 404, "no pack")
}

// TestAPI_KnownPacksFollowAReload: a pack whose servers all run on ports of
// its own is known from the config the servers serve now — after a reload
// that added it, ?pack= addresses it; after one that removed it, it is a
// 404 — not from the config the API was started with.
func TestAPI_KnownPacksFollowAReload(t *testing.T) {
	a := startPackAPI(t, nil, nil)
	path := "/api/logs/count" + testPackQ
	a.want(t, "GET", path, "", 404, "no pack")

	added := *a.cfg
	added.PackServers = []config.PackServer{{Source: testPack}}
	a.srv.Reload(&added, nil)
	a.want(t, "GET", path, "", 200, `"count":0`)

	started := *a.cfg
	a.srv.Reload(&started, nil)
	a.want(t, "GET", path, "", 404, "no pack")
}
