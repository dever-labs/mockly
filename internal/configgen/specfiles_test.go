package configgen

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

func TestSpecFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) string {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	users := write("proto/users.proto", `syntax = "proto3";
import "types.proto";
import public "shared/common.proto";
import "google/protobuf/timestamp.proto";
import "../outside.proto";
// import "commented.proto";
`)
	types := write("proto/types.proto", "syntax = \"proto3\";\nimport \"shared/common.proto\";\nimport \"users.proto\";\n")
	common := write("proto/shared/common.proto", "syntax = \"proto3\";\n")
	write("outside.proto", "syntax = \"proto3\";\n")
	write("proto/commented.proto", "syntax = \"proto3\";\n")
	abs := write("abs/events.yaml", "asyncapi: 3.0.0\n")

	cfg := &config.Config{Protocols: config.ProtocolsConfig{
		HTTP:      &config.HTTPConfig{OpenAPI: "api.yaml"},
		Kafka:     &config.KafkaConfig{AsyncAPI: "events.yaml"},
		MQTT:      &config.MQTTConfig{AsyncAPI: "events.yaml"}, // the same spec again
		AMQP:      &config.AMQPConfig{AsyncAPI: abs},
		NATS:      &config.NATSConfig{AsyncAPI: "nats.yaml"},
		WebSocket: &config.WebSocketConfig{AsyncAPI: "ws.yaml"},
		GRPC: &config.GRPCConfig{Services: []config.GRPCService{
			{Proto: "proto/users.proto"},
			{}, // hand-written mocks only
			{Proto: "missing.proto"},
		}},
	}}
	want := []string{
		filepath.Join(dir, "api.yaml"), // listed whether or not it exists
		filepath.Join(dir, "events.yaml"),
		abs,
		filepath.Join(dir, "nats.yaml"),
		filepath.Join(dir, "ws.yaml"),
		users, types, common,
		filepath.Join(dir, "missing.proto"),
	}
	if got := SpecFiles(cfg, dir); !reflect.DeepEqual(got, want) {
		t.Fatalf("SpecFiles =\n  %v\nwant\n  %v", got, want)
	}
	if got := SpecFiles(&config.Config{}, dir); len(got) != 0 {
		t.Fatalf("SpecFiles of a config without references = %v", got)
	}
}
