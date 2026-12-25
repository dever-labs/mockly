package pack_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

func TestComputeFootprint(t *testing.T) {
	cfg := &config.Config{Protocols: config.ProtocolsConfig{
		HTTP: &config.HTTPConfig{
			Enabled:   true,
			Port:      8080,
			Listeners: []config.HTTPListener{{Name: "admin", Port: 9000}},
			Mocks: []config.HTTPMock{
				{ID: "a", Request: config.HTTPRequest{Method: "GET", Path: "/api/payments"}},
				{ID: "b", Request: config.HTTPRequest{Path: "/api/health"}},
				{ID: "c", Request: config.HTTPRequest{PathRegex: `^/api/users/\d+$`}},
				{ID: "d", Listener: "admin", Request: config.HTTPRequest{Path: "/admin/metrics"}},
			},
		},
		GRPC: &config.GRPCConfig{
			Enabled: true, Port: 50051,
			Services: []config.GRPCService{{Mocks: []config.GRPCMock{{ID: "g", Method: "payments.v1.PaymentService/Get"}}}},
		},
		GraphQL:   &config.GraphQLConfig{Enabled: true, Port: 8081},
		WebSocket: &config.WebSocketConfig{Enabled: true, Port: 8090, Mocks: []config.WebSocketMock{{ID: "w", Path: "/ws"}}},
		Redis:     &config.RedisConfig{Enabled: true, Port: 6379}, // port-only, generic
		SMTP:      &config.SMTPConfig{Enabled: false, Port: 2525}, // disabled -> excluded
	}}

	fp := pack.ComputeFootprint(cfg)

	want := pack.Footprint{
		"http": {
			{Port: 8080, Paths: []string{"/api/health", "/api/payments", `re:^/api/users/\d+$`}},
			{Port: 9000, Paths: []string{"/admin/metrics"}},
		},
		"grpc":      {{Port: 50051, Services: []string{"payments.v1.PaymentService/Get"}}},
		"graphql":   {{Port: 8081, Paths: []string{"/graphql"}}},
		"websocket": {{Port: 8090, Paths: []string{"/ws"}}},
		"redis":     {{Port: 6379}},
	}

	if !reflect.DeepEqual(fp, want) {
		gotJSON, _ := json.MarshalIndent(fp, "", "  ")
		wantJSON, _ := json.MarshalIndent(want, "", "  ")
		t.Errorf("footprint mismatch\n got:\n%s\n want:\n%s", gotJSON, wantJSON)
	}

	if _, ok := fp["smtp"]; ok {
		t.Error("disabled SMTP protocol must not appear in footprint")
	}
}

func TestComputeFootprintEmpty(t *testing.T) {
	if fp := pack.ComputeFootprint(&config.Config{}); len(fp) != 0 {
		t.Errorf("empty config footprint = %v, want empty", fp)
	}
	if fp := pack.ComputeFootprint(nil); len(fp) != 0 {
		t.Errorf("nil config footprint = %v, want empty", fp)
	}
}

// Footprint JSON keys must be deterministic (sorted) so content digests are
// stable across builds.
func TestFootprintJSONDeterministic(t *testing.T) {
	fp := pack.Footprint{
		"grpc": {{Port: 50051}},
		"http": {{Port: 8080, Paths: []string{"/a"}}},
	}
	b, err := json.Marshal(fp)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"grpc":[{"port":50051}],"http":[{"port":8080,"paths":["/a"]}]}`
	if string(b) != want {
		t.Errorf("footprint JSON = %s, want %s", b, want)
	}
}

// TestComputeFootprintIncludesFTPPassiveRange: port_offset moves
// protocols.ftp.passive_port_start too, so the range belongs to what a pack
// binds. The manifest stays readable by a Mockly that doesn't know the field,
// and a footprint without one reads as before.
func TestComputeFootprintIncludesFTPPassiveRange(t *testing.T) {
	ftp := func(start int) pack.Footprint {
		return pack.ComputeFootprint(&config.Config{Protocols: config.ProtocolsConfig{
			FTP:   &config.FTPConfig{Enabled: true, Port: 2121, PassivePortStart: start},
			Redis: &config.RedisConfig{Enabled: true, Port: 6379},
		}})
	}
	fp := ftp(50000)
	want := pack.Footprint{
		"ftp":   {{Port: 2121, PassivePorts: &pack.PortRange{From: 50000, To: 50999}}},
		"redis": {{Port: 6379}},
	}
	if !reflect.DeepEqual(fp, want) {
		t.Fatalf("footprint = %+v, want %+v", fp, want)
	}
	raw, err := json.Marshal(fp)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(raw), `{"ftp":[{"port":2121,"passive_ports":{"from":50000,"to":50999}}],"redis":[{"port":6379}]}`; got != want {
		t.Fatalf("json = %s, want %s", got, want)
	}
	var back pack.Footprint
	if err := json.Unmarshal(raw, &back); err != nil || !reflect.DeepEqual(back, want) {
		t.Fatalf("round trip = %+v (%v)", back, err)
	}

	// The range ends at the last port there is; no range when the server
	// uses OS-assigned ports.
	if r := ftp(65000)["ftp"][0].PassivePorts; r == nil || r.From != 65000 || r.To != 65535 {
		t.Errorf("passive range from 65000 = %+v, want 65000-65535", r)
	}
	if r := ftp(0)["ftp"][0].PassivePorts; r != nil {
		t.Errorf("passive range without passive_port_start = %+v, want none", r)
	}
	// Disabled: not in the footprint at all.
	off := pack.ComputeFootprint(&config.Config{Protocols: config.ProtocolsConfig{FTP: &config.FTPConfig{Port: 2121, PassivePortStart: 50000}}})
	if len(off) != 0 {
		t.Errorf("disabled ftp footprint = %+v", off)
	}
}
