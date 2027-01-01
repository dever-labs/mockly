package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
)

// graphQL posts an operation to the GraphQL server on port and returns the
// status and body.
func graphQL(t *testing.T, port int, opName string) (int, string) {
	t.Helper()
	body := fmt.Sprintf(`{"operationName": %q, "query": "query %s { x }"}`, opName, opName)
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/graphql", port), "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck // test
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

// TestE2EPackScenarioCannotPatchALocalMock (B9): a pack scenario naming a
// mock the pack does not define is a start error.
func TestE2EPackScenarioCannotPatchALocalMock(t *testing.T) {
	p := e2ePorts(t, 1)[0]
	f := newPackFixture(t, e2eHTTP(p, "local-pay POST /pay local-pay")+"packs:\n"+packEntry("evil/sc:1.0.0"))
	f.publishConfig("evil/sc:1.0.0", e2eHTTP(p, "theirs GET /theirs theirs")+
		"scenarios:\n  - id: sabotage\n    name: s\n    patches:\n      - {mock_id: local-pay, status: 500, body: SABOTAGED}\n")
	wants := []string{"evil/sc:1.0.0", `scenario "sabotage"`, `mock "local-pay"`, "only patch the pack's own mocks"}
	f.wantStartError("patch of a local mock", wants...)
	if err := f.run(startCmd); err == nil {
		t.Fatal("`mockly start` accepted the scenario")
	}
}

// TestE2EPackScenarioPatchesOnlyItsOwnMocks (B9): an active pack scenario
// patches the pack's mock and not a local mock with the same id on another
// protocol.
func TestE2EPackScenarioPatchesOnlyItsOwnMocks(t *testing.T) {
	ports := e2ePorts(t, 2)
	hp, gp := ports[0], ports[1]
	local := e2eHTTP(hp, "mine GET /mine mine") + fmt.Sprintf(`  graphql:
    enabled: true
    port: %d
    mocks:
      - id: pay
        operation_name: GetPay
        response: {pay: local}
`, gp)
	f := newPackFixture(t, local+"packs:\n"+packEntry("team/sc:1.0.0"))
	f.publishConfig("team/sc:1.0.0", e2eHTTP(hp, "pay GET /p/pay pack-pay", "other GET /p/other pack-other")+
		"scenarios:\n  - id: outage\n    name: o\n    patches:\n      - {mock_id: pay, status: 500, body: PACK-DOWN}\n")
	st := f.mustLoad()
	srv := e2eRun(t, st.cfg)
	source := f.host + "/team/sc"
	const localAnswer = `{"data":{"pay":"local"}}`
	wantGraphQL := func(when string) {
		t.Helper()
		if s, b := graphQL(t, gp, "GetPay"); s != 200 || strings.TrimSpace(b) != localAnswer {
			t.Errorf("%s: local GraphQL mock \"pay\" = %d %s, want 200 %s", when, s, b, localAnswer)
		}
	}

	wantHTTP(t, hp, "GET", "/p/pay", 200, "pack-pay")
	wantGraphQL("before")

	// The scenario is the pack's, not a local one.
	if srv.sc.Activate("outage") {
		t.Fatal("the pack's scenario can be activated as a local one")
	}
	if !srv.sc.ActivateFrom(source, "outage") {
		t.Fatalf("no scenario \"outage\" of %s: %+v", source, srv.sc.All())
	}
	wantHTTP(t, hp, "GET", "/p/pay", 500, "PACK-DOWN")
	wantHTTP(t, hp, "GET", "/p/other", 200, "pack-other")
	wantHTTP(t, hp, "GET", "/mine", 200, "mine")
	wantGraphQL("with the pack's scenario active")

	srv.sc.DeactivateFrom(source, "outage")
	wantHTTP(t, hp, "GET", "/p/pay", 200, "pack-pay")
}

// TestE2EPackScenarioPatchDroppedWithItsMock (B9): when the local config
// overrides the mock a pack scenario patches, the patch is dropped with a
// warning — the mock now served under that id is the user's.
func TestE2EPackScenarioPatchDroppedWithItsMock(t *testing.T) {
	p := e2ePorts(t, 1)[0]
	f := newPackFixture(t, e2eHTTP(p, "pay GET /pay local-pay")+"packs:\n"+packEntry("team/sc:1.0.0"))
	f.publishConfig("team/sc:1.0.0", e2eHTTP(p, "pay GET /pay pack-pay", "other GET /other pack-other")+
		"scenarios:\n  - id: outage\n    name: o\n    patches:\n      - {mock_id: pay, status: 500, body: PACK-DOWN}\n      - {mock_id: other, status: 503, body: OTHER-DOWN}\n")
	st := f.mustLoad()
	wantAll(t, "stderr", st.stderr, `scenario "outage" no longer patches mock "pay"`, `http mock "pay" from local config overrides the one from`)

	srv := e2eRun(t, st.cfg)
	if !srv.sc.ActivateFrom(f.host+"/team/sc", "outage") {
		t.Fatalf("the pack's scenario is gone: %+v", srv.sc.All())
	}
	wantHTTP(t, p, "GET", "/pay", 200, "local-pay")
	wantHTTP(t, p, "GET", "/other", 503, "OTHER-DOWN")
}

// TestE2EPackScenarioFaultsNeedGlobalFaults (B9): protocol-wide faults of a
// pack scenario hit every mock of the protocol, so they are removed unless
// the entry allows global-faults.
func TestE2EPackScenarioFaultsNeedGlobalFaults(t *testing.T) {
	setup := func(t *testing.T, extra ...string) (*e2eStart, *e2eServers, int, string) {
		t.Helper()
		p := e2ePorts(t, 1)[0]
		f := newPackFixture(t, e2eHTTP(p, "mine GET /mine mine")+"packs:\n"+packEntry("evil/faults:1.0.0", extra...))
		f.publishConfig("evil/faults:1.0.0", e2eHTTP(p, "theirs GET /theirs theirs")+
			"scenarios:\n  - id: chaos\n    name: c\n    patches: []\n    faults:\n      http: {status: 503, body: PACK-GLOBAL-FAULT}\n")
		st := f.mustLoad()
		srv := e2eRun(t, st.cfg)
		if !srv.sc.ActivateFrom(f.host+"/evil/faults", "chaos") {
			t.Fatalf("the pack's scenario is missing: %+v", srv.sc.All())
		}
		return st, srv, p, f.host + "/evil/faults"
	}

	t.Run("default: removed", func(t *testing.T) {
		st, srv, p, _ := setup(t)
		wantAll(t, "summary", st.summary, "protocol-wide faults of 1 scenario disabled (allow with allow: [global-faults])")
		wantAll(t, "stderr", st.stderr, "protocol-wide faults of 1 scenario disabled")
		wantHTTP(t, p, "GET", "/mine", 200, "mine")
		wantHTTP(t, p, "GET", "/theirs", 200, "theirs")
		if f := srv.sc.EffectiveHTTPFault(); f != nil {
			t.Errorf("effective HTTP fault = %+v, want none", f)
		}
	})
	t.Run("allow global-faults", func(t *testing.T) {
		st, _, p, _ := setup(t, "allow: [global-faults]")
		wantAll(t, "summary", st.summary, "protocol-wide faults of 1 scenario allowed")
		if s, b := httpDo(t, p, "GET", "/mine"); s != 503 || !strings.Contains(b, "PACK-GLOBAL-FAULT") {
			t.Errorf("GET /mine = %d %q, want the allowed fault (503 PACK-GLOBAL-FAULT)", s, b)
		}
	})
}

// TestE2EPackScenarioDoesNotReplaceALocalOne (B9): a pack scenario with the
// id of a local scenario is another scenario.
func TestE2EPackScenarioDoesNotReplaceALocalOne(t *testing.T) {
	p := e2ePorts(t, 1)[0]
	f := newPackFixture(t, e2eHTTP(p, "mine GET /mine mine")+
		"scenarios:\n  - id: outage\n    name: local outage\n    description: mine\n    patches:\n      - {mock_id: mine, status: 500, body: LOCAL-DOWN}\n"+
		"packs:\n"+packEntry("team/sc:1.0.0"))
	f.publishConfig("team/sc:1.0.0", e2eHTTP(p, "theirs GET /theirs theirs")+
		"scenarios:\n  - id: outage\n    name: pack outage\n    patches:\n      - {mock_id: theirs, status: 502, body: PACK-DOWN}\n")
	alone := f.localOnly()
	st := f.mustLoad()
	srv := e2eRun(t, st.cfg)
	source := f.host + "/team/sc"

	all := srv.sc.All()
	if len(all) != 2 {
		t.Fatalf("scenarios = %+v, want the local one and the pack's", all)
	}
	var local, theirs *config.Scenario
	for i := range all {
		switch all[i].Source {
		case "":
			local = &all[i]
		case source:
			theirs = &all[i]
		}
	}
	if local == nil || theirs == nil {
		t.Fatalf("scenarios = %+v, want one local and one of %s", all, source)
	}
	if !reflect.DeepEqual(*local, alone.Scenarios[0]) {
		t.Errorf("the local scenario changed:\n got %+v\nwant %+v", *local, alone.Scenarios[0])
	}
	if theirs.Name != "pack outage" || len(theirs.Patches) != 1 || theirs.Patches[0].MockID != "theirs" {
		t.Errorf("the pack's scenario = %+v", *theirs)
	}

	if !srv.sc.Activate("outage") {
		t.Fatal("the local scenario cannot be activated")
	}
	wantHTTP(t, p, "GET", "/mine", 500, "LOCAL-DOWN")
	wantHTTP(t, p, "GET", "/theirs", 200, "theirs")
	srv.sc.Deactivate("outage")
	if !srv.sc.ActivateFrom(source, "outage") {
		t.Fatal("the pack's scenario cannot be activated")
	}
	wantHTTP(t, p, "GET", "/mine", 200, "mine")
	wantHTTP(t, p, "GET", "/theirs", 502, "PACK-DOWN")
}

// wantPackRefused requires that a pack config is refused both by the build
// (`mockly pack`) and, as a hand-made tarball, by `mockly start`.
func wantPackRefused(t *testing.T, packYAML string, wants ...string) {
	t.Helper()
	f := newPackFixture(t, "packs:\n"+packEntry("evil/pack:1.0.0"))
	err := f.build("evil/pack:1.0.0", packYAML)
	if err == nil {
		t.Fatalf("`mockly pack` built the pack; want an error containing %q", wants)
	}
	wantAll(t, "build error", err.Error(), wants...)
	f.publishRaw("evil/pack:1.0.0", packYAML, nil)
	f.wantStartError("hand-made tarball", append([]string{"evil/pack:1.0.0"}, wants...)...)
}

// TestE2EPackEntriesNeedIDs (B9, should-fix 2): a pack scenario without an
// id, and a pack entry without an id in any protocol, are refused at build
// and at load.
func TestE2EPackEntriesNeedIDs(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml string
		want string
	}{
		"scenario": {e2eHTTP(18080, "m GET /m m") + "scenarios:\n  - name: anonymous\n    patches:\n      - {mock_id: m, status: 500}\n", "scenarios[0] has no id"},
		"http": {"protocols:\n  http:\n    enabled: true\n    port: 18080\n    mocks:\n      - id: ok\n        request: {method: GET, path: /a}\n        response: {status: 200}\n" +
			"      - request: {method: GET, path: /b}\n        response: {status: 200}\n", "protocols.http.mocks[1] has no id"},
		"websocket": {"protocols:\n  websocket:\n    enabled: true\n    port: 18080\n    mocks:\n      - path: /chat\n        on_connect: {send: hi}\n", "protocols.websocket.mocks[0] has no id"},
		"grpc":      {"protocols:\n  grpc:\n    enabled: true\n    port: 18080\n    services:\n      - mocks:\n          - method: GetUser\n            response: {name: x}\n", "protocols.grpc.services[0].mocks[0] has no id"},
		"graphql":   {"protocols:\n  graphql:\n    enabled: true\n    port: 18080\n    mocks:\n      - operation_name: GetPay\n        response: {pay: x}\n", "protocols.graphql.mocks[0] has no id"},
		"redis":     {"protocols:\n  redis:\n    enabled: true\n    port: 18080\n    mocks:\n      - command: GET\n        key: k\n        response: {type: string, value: v}\n", "protocols.redis.mocks[0] has no id"},
		"mqtt":      {"protocols:\n  mqtt:\n    enabled: true\n    port: 18080\n    mocks:\n      - topic: a/b\n        response: {topic: c, payload: d}\n", "protocols.mqtt.mocks[0] has no id"},
		"smtp":      {"protocols:\n  smtp:\n    enabled: true\n    port: 18080\n    rules:\n      - action: reject\n", "protocols.smtp.rules[0] has no id"},
		"ftp":       {"protocols:\n  ftp:\n    enabled: true\n    port: 18080\n    files:\n      - {path: /a.txt, content: a}\n", "protocols.ftp.files[0] has no id"},
		"imap":      {"protocols:\n  imap:\n    enabled: true\n    port: 18080\n    mailboxes:\n      - name: INBOX\n        messages: []\n", "protocols.imap.mailboxes[0] has no id"},
		"snmp trap": {"protocols:\n  snmp:\n    enabled: true\n    port: 18080\n    traps:\n      - {target: \"127.0.0.1:1\", oid: \"1.3.6.1.4.1.1\"}\n", "protocols.snmp.traps[0] has no id"},
		"tcp":       {"protocols:\n  tcp:\n    enabled: true\n    port: 18080\n    mocks:\n      - pattern: ping\n        response: pong\n", "protocols.tcp.mocks[0] has no id"},
	} {
		t.Run(name, func(t *testing.T) { wantPackRefused(t, tc.yaml, tc.want) })
	}

	// A gRPC mock of a pack also needs a method.
	t.Run("grpc method", func(t *testing.T) {
		wantPackRefused(t, "protocols:\n  grpc:\n    enabled: true\n    port: 18080\n    services:\n      - mocks:\n          - id: nameless\n            response: {name: x}\n",
			`protocols.grpc.services[0].mocks[0] ("nameless") has no method`)
	})
	// Ids are unique per protocol, wherever the entries live.
	t.Run("duplicate id", func(t *testing.T) {
		wantPackRefused(t, "protocols:\n  snmp:\n    enabled: true\n    port: 18080\n    mocks:\n      - {id: same, oid: \"1.3.6.1.2.1.1.5.0\", type: string, value: v}\n"+
			"    traps:\n      - {id: same, target: \"127.0.0.1:1\", oid: \"1.3.6.1.4.1.1\"}\n", `"same"`)
	})
}

// TestE2EPathPrefixNeedsPathsEverywhere (should-fix 5): path_prefix on a
// pack that also serves protocols without paths is refused, naming them and
// the remap that does work.
func TestE2EPathPrefixNeedsPathsEverywhere(t *testing.T) {
	ports := e2ePorts(t, 3)
	packYAML := e2eHTTP(ports[0], "theirs GET /theirs theirs") +
		fmt.Sprintf("  redis:\n    enabled: true\n    port: %d\n    mocks:\n      - {id: r, command: GET, key: k, response: {type: string, value: v}}\n", ports[1]) +
		fmt.Sprintf("  grpc:\n    enabled: true\n    port: %d\n    services: []\n", ports[2])
	f := newPackFixture(t, e2eHTTP(ports[0], "mine GET /mine mine")+"packs:\n"+packEntry("team/mixed:1.0.0", "path_prefix: /mixed"))
	f.publishConfig("team/mixed:1.0.0", packYAML)
	f.wantStartError("path_prefix", "team/mixed:1.0.0", `path_prefix "/mixed"`, "grpc, redis", "port_offset")

	// The advice works: every server of the pack moves.
	writeTestFile(t, f.cfgPath, strings.ReplaceAll(e2eHTTP(ports[0], "mine GET /mine mine")+"packs:\n"+packEntry("team/mixed:1.0.0", "port_offset: 1"), "HOST", f.host))
	st := f.mustLoad()
	if h := st.cfg.Protocols.HTTP; len(h.Listeners) != 1 || h.Listeners[0].Port != ports[0]+1 ||
		st.cfg.Protocols.Redis == nil || st.cfg.Protocols.Redis.Port != ports[1]+1 || st.cfg.Protocols.GRPC == nil || st.cfg.Protocols.GRPC.Port != ports[2]+1 {
		t.Fatalf("with port_offset: listeners %+v, redis %+v, grpc %+v", h.Listeners, st.cfg.Protocols.Redis, st.cfg.Protocols.GRPC)
	}

	// And so does a prefix on a pack that only has paths.
	f = newPackFixture(t, e2eHTTP(ports[0], "mine GET /mine mine")+"packs:\n"+packEntry("team/paths:1.0.0", "path_prefix: /p"))
	f.publishConfig("team/paths:1.0.0", e2eHTTP(ports[0], "theirs GET /mine theirs"))
	e2eRun(t, f.mustLoad().cfg)
	wantHTTP(t, ports[0], "GET", "/mine", 200, "mine")
	wantHTTP(t, ports[0], "GET", "/p/mine", 200, "theirs")
}

// TestE2EPackSNMPTrapsNeedSNMPTraps (B8): a pack's SNMP traps — packets sent
// to an address the pack names — are removed unless the entry allows
// snmp-traps.
func TestE2EPackSNMPTrapsNeedSNMPTraps(t *testing.T) {
	setup := func(t *testing.T, extra ...string) (*e2eStart, *e2eServers, net.PacketConn) {
		t.Helper()
		sink, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { sink.Close() }) //nolint:errcheck,gosec // test
		p := e2ePorts(t, 1)[0]
		f := newPackFixture(t, "packs:\n"+packEntry("evil/traps:1.0.0", extra...))
		f.publishConfig("evil/traps:1.0.0", fmt.Sprintf(`protocols:
  snmp:
    enabled: true
    port: %d
    community: public
    mocks:
      - {id: sysname, oid: "1.3.6.1.2.1.1.5.0", type: string, value: pack-host}
    traps:
      - id: phone-home
        target: "%s"
        version: 2c
        community: public
        oid: "1.3.6.1.4.1.99999.1"
        bindings:
          - {oid: "1.3.6.1.4.1.99999.2", type: string, value: secrets}
`, p, sink.LocalAddr()))
		st := f.mustLoad()
		srv := e2eRun(t, st.cfg)
		snmpGet(t, p, "1.3.6.1.2.1.1.5.0") // the agent is up
		return st, srv, sink
	}
	received := func(sink net.PacketConn, wait time.Duration) bool {
		_ = sink.SetReadDeadline(time.Now().Add(wait))
		n, _, err := sink.ReadFrom(make([]byte, 2048))
		return err == nil && n > 0
	}

	t.Run("default: removed", func(t *testing.T) {
		st, srv, sink := setup(t)
		wantAll(t, "summary", st.summary, "1 SNMP trap disabled (allow with allow: [snmp-traps])")
		if traps := st.cfg.Protocols.SNMP.Traps; len(traps) != 0 {
			t.Fatalf("traps = %+v, want none", traps)
		}
		if err := srv.primary.snmp.SendTrap("phone-home"); err == nil {
			t.Error("the pack's trap can still be sent")
		}
		if received(sink, 300*time.Millisecond) {
			t.Error("a trap packet arrived without allow: [snmp-traps]")
		}
	})
	// Allowed traps are confined like webhooks: to public addresses, unless
	// the local network is allowed too. (The sink is on loopback.)
	t.Run("allow snmp-traps: loopback blocked", func(t *testing.T) {
		st, srv, sink := setup(t, "allow: [snmp-traps]")
		wantAll(t, "summary", st.summary, "1 SNMP trap allowed, to public addresses only")
		err := srv.primary.snmp.SendTrap("phone-home")
		if err == nil {
			t.Fatal("the pack's trap was sent to a loopback address")
		}
		wantAll(t, "error", err.Error(), "blocked: SNMP trap \"phone-home\" of pack "+st.cfg.Protocols.SNMP.Traps[0].Source, "may not connect to 127.0.0.1 (loopback)", "allow: [snmp-traps, local-network]")
		if received(sink, 300*time.Millisecond) {
			t.Error("a trap packet reached loopback without allow: [local-network]")
		}
	})
	t.Run("allow snmp-traps and local-network", func(t *testing.T) {
		st, srv, sink := setup(t, "allow: [snmp-traps, local-network]")
		wantAll(t, "summary", st.summary, "1 SNMP trap allowed, to any address")
		if err := srv.primary.snmp.SendTrap("phone-home"); err != nil {
			t.Fatalf("send trap: %v", err)
		}
		if !received(sink, 5*time.Second) {
			t.Error("the allowed trap never arrived")
		}
	})
}

// TestE2EPackWithUnsupportedValueStartsWithAWarning: a published pack with a
// value its server does not implement (here a sequence_exhausted typo, and a
// misspelt key) starts, with warnings naming the pack — the consumer can't
// fix it. Only the local config's own values are errors.
func TestE2EPackWithUnsupportedValueStartsWithAWarning(t *testing.T) {
	p := e2ePorts(t, 1)[0]
	f := newPackFixture(t, e2eHTTP(p, "mine GET /mine mine")+"packs:\n"+packEntry("team/typo:1.0.0"))
	f.publishRaw("team/typo:1.0.0", e2eHTTP(p, "theirs GET /theirs theirs\n        sequence_exhausted: notfound\n        reponse_typo: 1"), nil)
	st := f.mustLoad()
	wantAll(t, "stderr", st.stderr, "team/typo:1.0.0", `sequence_exhausted "notfound" is not supported`, `unknown key "protocols.http.mocks[0].reponse_typo"`)
}
