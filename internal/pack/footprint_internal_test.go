package pack

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// TestCheckFootprintComparesOnlyWhatThePreCheckUses is the regression test
// for packs being tied to their builder's footprint generator: the declared
// footprint had to equal ComputeFootprint's output field for field, so any
// later Mockly that describes the same config differently would have refused
// every pack published before it.
func TestCheckFootprintComparesOnlyWhatThePreCheckUses(t *testing.T) {
	cfg := &config.Config{Protocols: config.ProtocolsConfig{
		HTTP: &config.HTTPConfig{
			Enabled: true, Port: 8080,
			Listeners: []config.HTTPListener{{Name: "admin", Port: 9000}},
			Mocks:     []config.HTTPMock{{ID: "a", Request: config.HTTPRequest{Method: "GET", Path: "/a"}}},
		},
		GRPC:    &config.GRPCConfig{Enabled: true, Port: 50051, Services: []config.GRPCService{{Mocks: []config.GRPCMock{{ID: "g", Method: "S/Get"}}}}},
		GraphQL: &config.GraphQLConfig{Enabled: true, Port: 8081},
		FTP:     &config.FTPConfig{Enabled: true, Port: 2121, PassivePortStart: 50000},
	}}
	exact := func() Footprint {
		var fp Footprint
		raw, _ := json.Marshal(ComputeFootprint(cfg))
		if err := json.Unmarshal(raw, &fp); err != nil {
			t.Fatal(err)
		}
		return fp
	}

	for name, tc := range map[string]struct {
		mutate  func(Footprint)
		wantErr string // "" = accepted
		warning string // "" = no warning
	}{
		"as computed": {mutate: func(Footprint) {}},

		// Description: free to differ.
		"http ports reordered and repeated": {mutate: func(fp Footprint) {
			fp["http"] = []Endpoint{{Port: 9000}, {Port: 8080, Paths: []string{"/a"}}, {Port: 9000, Paths: []string{"/z"}}}
		}},
		"other http paths":       {mutate: func(fp Footprint) { fp["http"][0].Paths = []string{"GET /a", "/b"} }},
		"no http paths":          {mutate: func(fp Footprint) { fp["http"][0].Paths = nil }},
		"other grpc services":    {mutate: func(fp Footprint) { fp["grpc"][0].Services = []string{"pkg.S/Get"} }},
		"paths on a port-only":   {mutate: func(fp Footprint) { fp["ftp"][0].Paths = []string{"/pub"} }},
		"graphql path left out":  {mutate: func(fp Footprint) { fp["graphql"][0].Paths = nil }},
		"graphql path empty":     {mutate: func(fp Footprint) { fp["graphql"][0].Paths = []string{""} }},
		"graphql path, and more": {mutate: func(fp Footprint) { fp["graphql"][0].Paths = []string{"/graphql", "/other"} }},

		// Understated: refused.
		"protocol left out":      {mutate: func(fp Footprint) { delete(fp, "grpc") }, wantErr: "grpc on port 50051"},
		"protocol without ports": {mutate: func(fp Footprint) { fp["grpc"] = nil }, wantErr: "grpc on port 50051"},
		"http listener left out": {mutate: func(fp Footprint) { fp["http"] = fp["http"][:1] }, wantErr: "http on port 9000"},
		"another port":           {mutate: func(fp Footprint) { fp["grpc"][0].Port = 50052 }, wantErr: "grpc on port 50051"},
		"graphql at another path": {
			mutate:  func(fp Footprint) { fp["graphql"][0].Paths = []string{"/gql"} },
			wantErr: "graphql on port 8081 at /graphql (declared at /gql)",
		},
		"passive range left out": {mutate: func(fp Footprint) { fp["ftp"][0].PassivePorts = nil }, wantErr: "ftp passive ports 50000-50999"},
		"passive range too short": {
			mutate:  func(fp Footprint) { fp["ftp"][0].PassivePorts = &PortRange{From: 50000, To: 50099} },
			wantErr: "ftp passive ports 50000-50999",
		},
		"passive range elsewhere": {
			mutate:  func(fp Footprint) { fp["ftp"][0].PassivePorts = &PortRange{From: 40000, To: 40999} },
			wantErr: "ftp passive ports 50000-50999",
		},

		// Overstated: accepted, with a warning.
		"extra protocol":       {mutate: func(fp Footprint) { fp["redis"] = []Endpoint{{Port: 6379}} }, warning: "redis on port 6379"},
		"extra http port":      {mutate: func(fp Footprint) { fp["http"] = append(fp["http"], Endpoint{Port: 9001}) }, warning: "http on port 9001"},
		"wider passive range":  {mutate: func(fp Footprint) { fp["ftp"][0].PassivePorts.To = 51999 }, warning: "ftp passive ports 50000-51999"},
		"extra passive range":  {mutate: func(fp Footprint) { fp["grpc"][0].PassivePorts = &PortRange{From: 1, To: 2} }, warning: "grpc passive ports 1-2"},
		"extra, and all there": {mutate: func(fp Footprint) { fp["smtp"] = []Endpoint{{Port: 2525}, {Port: 2526}} }, warning: "smtp on port 2525; smtp on port 2526"},
	} {
		t.Run(name, func(t *testing.T) {
			fp := exact()
			tc.mutate(fp)
			warnings, err := checkFootprint(&Manifest{Footprint: fp}, cfg, "reg.example/team/a:1.0.0")
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "reg.example/team/a:1.0.0")):
				t.Fatalf("err = %v, want the pack refused for %q", err, tc.wantErr)
			}
			if tc.warning == "" && len(warnings) > 0 {
				t.Fatalf("warnings = %q, want none", warnings)
			}
			if tc.warning != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], tc.warning) || !strings.Contains(warnings[0], "reg.example/team/a:1.0.0")) {
				t.Fatalf("warnings = %q, want one naming the pack and %q", warnings, tc.warning)
			}
		})
	}
}

func TestFootprintString(t *testing.T) {
	fp := Footprint{
		"http":    {{Port: 9000}, {Port: 8080, Paths: []string{"/a"}}, {Port: 9000}},
		"graphql": {{Port: 8081}},
		"ftp":     {{Port: 2121, PassivePorts: &PortRange{From: 50000, To: 50999}}},
		"empty":   nil,
	}
	const want = "ftp on 2121 (passive ports 50000-50999); graphql on 8081 at /graphql; http on 8080, 9000"
	if got := footprintString(fp); got != want {
		t.Errorf("footprintString = %q, want %q", got, want)
	}
	if got := footprintString(Footprint{}); got != "nothing" {
		t.Errorf("footprintString of nothing = %q", got)
	}
}
