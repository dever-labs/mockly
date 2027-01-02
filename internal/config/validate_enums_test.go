package config

import (
	"strings"
	"testing"
)

// wantOneError runs Validate and requires exactly one error containing every
// part.
func wantOneError(t *testing.T, cfg *Config, parts ...string) {
	t.Helper()
	errs := Validate(cfg)
	if len(errs) != 1 {
		t.Fatalf("got %d errors, want 1: %v", len(errs), errs)
	}
	for _, p := range parts {
		if !strings.Contains(errs[0].Error(), p) {
			t.Errorf("error %q does not contain %q", errs[0], p)
		}
	}
}

func wantNoErrors(t *testing.T, cfg *Config) {
	t.Helper()
	if errs := Validate(cfg); len(errs) != 0 {
		t.Fatalf("want no errors, got %v", errs)
	}
}

func httpMock(id string) HTTPMock {
	return HTTPMock{ID: id, Request: HTTPRequest{Method: "GET", Path: "/" + id}}
}

func TestValidateEnums_HTTPAuthType(t *testing.T) {
	for _, typ := range []string{"bearer", "Basic", "api_key", "apikey", "ntlm", "DIGEST"} {
		cfg := defaults()
		m := httpMock("a")
		m.Request.Auth = &HTTPAuth{Type: typ}
		cfg.Protocols.HTTP = &HTTPConfig{Enabled: true, Port: 8080, Mocks: []HTTPMock{m}}
		wantNoErrors(t, &cfg)
	}
	cfg := defaults()
	m := httpMock("a")
	m.Request.Auth = &HTTPAuth{Type: "oauth"}
	cfg.Protocols.HTTP = &HTTPConfig{Enabled: true, Port: 8080, Mocks: []HTTPMock{m}}
	wantOneError(t, &cfg, `protocols.http.mocks[0] ("a").request.auth`, `type "oauth" is not supported`, "bearer, basic, api_key, ntlm, digest")

	m.Request.Auth = &HTTPAuth{}
	cfg.Protocols.HTTP.Mocks = []HTTPMock{m}
	wantOneError(t, &cfg, "type must be set")
}

func TestValidateEnums_SequenceExhausted(t *testing.T) {
	for _, v := range []string{"", "hold_last", "loop", "not_found"} {
		cfg := defaults()
		m := httpMock("a")
		m.SequenceExhausted = v
		cfg.Protocols.HTTP = &HTTPConfig{Enabled: true, Port: 8080, Mocks: []HTTPMock{m}}
		wantNoErrors(t, &cfg)
	}
	cfg := defaults()
	m := httpMock("a")
	m.SequenceExhausted = "notfound" // used to behave as hold_last
	cfg.Protocols.HTTP = &HTTPConfig{Enabled: true, Port: 8080, Mocks: []HTTPMock{m}}
	wantOneError(t, &cfg, `sequence_exhausted "notfound"`, "hold_last, loop, not_found")
}

func TestValidateEnums_DNSRecordType(t *testing.T) {
	cfg := defaults()
	cfg.Protocols.DNS = &DNSConfig{Enabled: true, Mocks: []DNSMock{
		{ID: "a", Type: "a"}, {ID: "aaaa", Type: "AAAA"}, {ID: "srv", Type: "SRV"}, {ID: "ptr", Type: "ptr"},
	}}
	wantNoErrors(t, &cfg)
	cfg.Protocols.DNS.Mocks = append(cfg.Protocols.DNS.Mocks, DNSMock{ID: "bad", Type: "AAA"})
	wantOneError(t, &cfg, `protocols.dns.mocks[4] ("bad")`, `type "AAA"`, "A, AAAA, CNAME, MX, TXT, NS, PTR, SRV")
	cfg.Protocols.DNS.Mocks = []DNSMock{{ID: "none"}}
	wantOneError(t, &cfg, "type must be set")
}

func TestValidateEnums_Redis(t *testing.T) {
	cfg := defaults()
	cfg.Protocols.Redis = &RedisConfig{Enabled: true, Mode: "Stateful", Mocks: []RedisMock{
		{ID: "a", Response: RedisResponse{Type: ""}},
		{ID: "b", Response: RedisResponse{Type: "null"}},
		{ID: "c", Response: RedisResponse{Type: "ARRAY"}},
	}}
	wantNoErrors(t, &cfg)
	cfg.Protocols.Redis.Mocks = append(cfg.Protocols.Redis.Mocks, RedisMock{ID: "d", Response: RedisResponse{Type: "hash"}})
	wantOneError(t, &cfg, `protocols.redis.mocks[3] ("d").response`, `type "hash"`, "string, bulk, integer, array, error, nil")
	cfg.Protocols.Redis.Mocks = nil
	cfg.Protocols.Redis.Mode = "static" // the default's name
	wantNoErrors(t, &cfg)
	cfg.Protocols.Redis.Mode = "memory"
	wantOneError(t, &cfg, `protocols.redis: mode "memory"`, "stateful")
}

func TestValidateEnums_SNMP(t *testing.T) {
	cfg := defaults()
	cfg.Protocols.SNMP = &SNMPConfig{Enabled: true,
		Mocks:   []SNMPMock{{ID: "a", Type: "Counter64"}, {ID: "b", Type: "oid"}, {ID: "c"}},
		V3Users: []SNMPUser{{Username: "u", AuthProtocol: "SHA256", PrivProtocol: "aes"}},
		Traps:   []SNMPTrap{{ID: "t", Version: "2c", Bindings: []SNMPTrapBinding{{Type: "timeticks"}}}},
	}
	wantNoErrors(t, &cfg)
	// The server sends v2c for anything but "1" and "3": every spelling of
	// v2c worked.
	for _, v := range []string{"1", "2", "2c", "v2c", "V2C", "3"} {
		cfg.Protocols.SNMP.Traps[0].Version = v
		wantNoErrors(t, &cfg)
	}
	cfg.Protocols.SNMP.Traps[0].Version = "2c"

	cfg.Protocols.SNMP.Mocks[0].Type = "gauge64"
	wantOneError(t, &cfg, `protocols.snmp.mocks[0] ("a")`, `type "gauge64"`, "counter64")
	cfg.Protocols.SNMP.Mocks[0].Type = ""

	cfg.Protocols.SNMP.V3Users[0].AuthProtocol = "sha1"
	wantOneError(t, &cfg, `v3_users[0] ("u")`, `auth_protocol "sha1"`)
	cfg.Protocols.SNMP.V3Users[0].AuthProtocol = ""
	cfg.Protocols.SNMP.V3Users[0].PrivProtocol = "3des"
	wantOneError(t, &cfg, `priv_protocol "3des"`)
	cfg.Protocols.SNMP.V3Users[0].PrivProtocol = ""

	cfg.Protocols.SNMP.Traps[0].Version = "v3" // used to send v2c
	wantOneError(t, &cfg, `traps[0] ("t")`, `version "v3"`, "1, 2c, 3")
	cfg.Protocols.SNMP.Traps[0].Version = ""
	cfg.Protocols.SNMP.Traps[0].Bindings[0].Type = "float"
	wantOneError(t, &cfg, `traps[0] ("t").bindings[0]`, `type "float"`)
}

func TestValidateEnums_GraphQLAndMQTT(t *testing.T) {
	cfg := defaults()
	cfg.Protocols.GraphQL = &GraphQLConfig{Enabled: true, Mocks: []GraphQLMock{{ID: "q", OperationType: "Query"}}}
	cfg.Protocols.MQTT = &MQTTConfig{Enabled: true, Mocks: []MQTTMock{{ID: "m", Response: &MQTTResponse{QoS: 2}}}}
	wantNoErrors(t, &cfg)

	cfg.Protocols.GraphQL.Mocks[0].OperationType = "fetch"
	wantOneError(t, &cfg, `protocols.graphql.mocks[0] ("q")`, `operation_type "fetch"`, "query, mutation, subscription")
	cfg.Protocols.GraphQL.Mocks[0].OperationType = ""

	cfg.Protocols.MQTT.Mocks[0].Response.QoS = 3
	wantOneError(t, &cfg, `protocols.mqtt.mocks[0] ("m").response: qos 3`, "0, 1, 2")
}

func TestValidateEnums_ScenarioFaults(t *testing.T) {
	cfg := defaults()
	cfg.Scenarios = []Scenario{{ID: "s", Faults: &ProtocolFaults{
		DNS:       &DNSFault{Rcode: "nxdomain"},
		GRPC:      &GRPCFault{Code: "NOT_FOUND"},
		IMAP:      &IMAPFault{Response: "BYE"},
		Memcached: &MemcachedFault{ErrorType: "CLIENT_ERROR"},
	}}}
	wantNoErrors(t, &cfg)
	f := cfg.Scenarios[0].Faults
	// Values the servers take as well: numeric codes, any case of an IMAP
	// status, memcached's bare ERROR.
	f.DNS.Rcode, f.GRPC.Code, f.IMAP.Response, f.Memcached.ErrorType = "3", "14", "bad", "ERROR"
	wantNoErrors(t, &cfg)
	f.DNS.Rcode = "16"
	wantOneError(t, &cfg, `rcode "16"`, "or a number 1-15")
	f.DNS.Rcode = ""
	f.GRPC.Code = "0"
	wantOneError(t, &cfg, `code "0"`, "or a number 1-16")
	f.GRPC.Code, f.IMAP.Response, f.Memcached.ErrorType = "", "", ""

	f.DNS.Rcode = "TIMEOUT"
	wantOneError(t, &cfg, `scenarios[0] ("s").faults.dns: rcode "TIMEOUT"`, "NXDOMAIN, SERVFAIL")
	f.DNS.Rcode = ""
	f.GRPC.Code = "ABORTED"
	wantOneError(t, &cfg, `faults.grpc: code "ABORTED"`, "UNAVAILABLE")
	f.GRPC.Code = ""
	f.IMAP.Response = "OK"
	wantOneError(t, &cfg, `faults.imap: response "OK"`, "NO, BAD, BYE")
	f.IMAP.Response = ""
	f.Memcached.ErrorType = "ERR"
	wantOneError(t, &cfg, `faults.memcached: error_type "ERR"`, "SERVER_ERROR, CLIENT_ERROR")
}

func TestValidateRecordConfig_Target(t *testing.T) {
	cases := []struct {
		name, target, want string
	}{
		{"empty", "", "enabled but target is empty"},
		{"blank", "   ", "enabled but target is empty"},
		{"relative", "/api", `target "/api" is not a valid absolute URL`},
		{"no host", "http://", `target "http://" is not a valid absolute URL`},
		{"unparsable", "http://[::1", `target "http://[::1" is not a valid absolute URL`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaults()
			cfg.Protocols.HTTP = &HTTPConfig{Enabled: true, Port: 8080, Record: &HTTPRecordConfig{Enabled: true, Target: tc.target}}
			wantOneError(t, &cfg, "protocols.http.record: ", tc.want)
		})
	}
	cfg := defaults()
	cfg.Protocols.HTTP = &HTTPConfig{Enabled: true, Port: 8080, Record: &HTTPRecordConfig{Enabled: true, Target: "https://api.example.com"}}
	wantNoErrors(t, &cfg)
	// Disabled record mode isn't checked: the target is not used.
	cfg.Protocols.HTTP.Record = &HTTPRecordConfig{Target: "nonsense"}
	wantNoErrors(t, &cfg)
}

func TestWarnings_ScenarioPatchOfUnknownMock(t *testing.T) {
	cfg := defaults()
	cfg.Protocols.HTTP = &HTTPConfig{Enabled: true, Port: 8080, Mocks: []HTTPMock{httpMock("charge")}}
	cfg.Protocols.GraphQL = &GraphQLConfig{Enabled: true, Mocks: []GraphQLMock{{ID: "gql"}}}
	// Only HTTP and GraphQL mocks are patched (scenarios.Store.PatchFor):
	// a gRPC mock's id does not count.
	cfg.Protocols.GRPC = &GRPCConfig{Enabled: true, Services: []GRPCService{{Mocks: []GRPCMock{{ID: "grpc-get"}}}}}
	cfg.Scenarios = []Scenario{{ID: "timeout", Patches: []MockPatch{{MockID: "charge"}, {MockID: "gql"}, {MockID: "grpc-get"}}}}
	// Not an error: the SDKs add the mocks over the API after start.
	wantNoErrors(t, &cfg)
	w := Warnings(&cfg)
	if len(w) != 1 || !strings.Contains(w[0], `scenarios[0].patches[2]: scenario "timeout" patches mock "grpc-get", which no HTTP or GraphQL mock`) ||
		!strings.Contains(w[0], "management API") {
		t.Fatalf("warnings = %q, want one for grpc-get that says API-added mocks are fine", w)
	}

	// A pack's scenarios are the pack merge's to check.
	cfg.Scenarios = []Scenario{{ID: "p", Source: "h/t/p", Patches: []MockPatch{{MockID: "nope"}}}}
	if w := Warnings(&cfg); len(w) != 0 {
		t.Errorf("warnings for a pack scenario = %q", w)
	}
}

func TestWarnings_PackServerMocksCount(t *testing.T) {
	cfg := defaults()
	cfg.PackServers = []PackServer{{Label: "p", Protocols: ProtocolsConfig{
		HTTP: &HTTPConfig{Enabled: true, Port: 18080, Mocks: []HTTPMock{{ID: "pack-get", Source: "h/t/p"}}},
	}}}
	cfg.Scenarios = []Scenario{{ID: "s", Patches: []MockPatch{{MockID: "pack-get"}}}}
	if w := Warnings(&cfg); len(w) != 0 {
		t.Fatalf("warnings = %q, want none", w)
	}
}

// Entries a pack brought in are not held to ValidateValues: the pack load
// warns about them instead.
func TestValidateValues_SkipsPackEntries(t *testing.T) {
	cfg := defaults()
	cfg.Protocols.DNS = &DNSConfig{Enabled: true, Mocks: []DNSMock{{ID: "p", Type: "AAA", Source: "h/t/p"}}}
	cfg.Protocols.Redis = &RedisConfig{Enabled: true, Mode: "memory"}
	cfg.PackProtocols = map[string]string{"redis": "h/t/p"}
	cfg.Scenarios = []Scenario{{ID: "s", Source: "h/t/p", Faults: &ProtocolFaults{DNS: &DNSFault{Rcode: "TIMEOUT"}}}}
	wantNoErrors(t, &cfg)
	cfg.Protocols.DNS.Mocks[0].Source = ""
	wantOneError(t, &cfg, `type "AAA"`)
}

func TestDefaults(t *testing.T) {
	cfg := Defaults()
	if !cfg.Mockly.UI.Enabled || cfg.Mockly.UI.Port != 0 || cfg.Mockly.API.Port != 9091 {
		t.Errorf("Defaults().Mockly = %+v, want the UI enabled (no separate port) and the API on 9091", cfg.Mockly)
	}
	if cfg.Protocols != (ProtocolsConfig{}) {
		t.Errorf("Defaults() enables protocols: %+v", cfg.Protocols)
	}
	wantNoErrors(t, &cfg)
}
