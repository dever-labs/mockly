package registry_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/registry"
)

// TestExampleConfig loads configs/registry.example.yaml through the real
// loader and starts a server from it, so the example can't rot — and checks
// it mentions every field the config has, so a new field can't be left out.
func TestExampleConfig(t *testing.T) {
	const path = "../../configs/registry.example.yaml"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := registry.LoadConfig(path)
	if err != nil {
		t.Fatalf("the example config doesn't load: %v", err)
	}

	// The deployment it describes: standalone, public reads, token-gated
	// publish, JSON logs behind a TLS-terminating proxy.
	if cfg.Upstream != nil || cfg.Private || cfg.TLS != nil {
		t.Errorf("the example should be standalone, public-read and proxy-terminated: upstream=%v private=%v tls=%v", cfg.Upstream, cfg.Private, cfg.TLS)
	}
	if cfg.Listen != ":5000" || cfg.LogFormat != "json" || !cfg.TrustProxy || cfg.MetricsListen == "" || cfg.ShutdownGrace <= 0 || len(cfg.Tokens) == 0 {
		t.Errorf("unexpected example values: %+v", cfg)
	}
	for _, tc := range cfg.Tokens {
		if tc.Env != "" {
			t.Setenv(tc.Env, "example-secret-for-"+tc.Name)
		}
	}
	cfg.Storage = t.TempDir() // the example's own path is the pod's volume
	cfg.MetricsListen = "127.0.0.1:0"
	srv, err := registry.New(*cfg, nil)
	if err != nil {
		t.Fatalf("the example config doesn't start: %v", err)
	}
	srv.Close()

	// Every field, including those of the blocks the example leaves
	// commented out, appears as "key:" somewhere in the file.
	var missing []string
	var walk func(reflect.Type, string)
	walk = func(typ reflect.Type, prefix string) {
		for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct {
			return
		}
		for i := range typ.NumField() {
			f := typ.Field(i)
			key, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			if key == "" {
				continue
			}
			if !bytes.Contains(raw, []byte(key+":")) {
				missing = append(missing, prefix+key)
			}
			if f.Type != reflect.TypeFor[time.Duration]() {
				walk(f.Type, prefix+key+".")
			}
		}
	}
	walk(reflect.TypeFor[registry.Config](), "")
	if len(missing) > 0 {
		t.Errorf("configs/registry.example.yaml doesn't mention: %s", strings.Join(missing, ", "))
	}

	// The commented-out blocks are valid config too: with every "#   " line
	// uncommented, the file still parses (the loader rejects unknown keys).
	var full strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, "#   "); ok {
			line = rest
		}
		fmt.Fprintln(&full, line)
	}
	fullPath := filepath.Join(t.TempDir(), "registry.full.yaml")
	if err := os.WriteFile(fullPath, []byte(full.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	fullCfg, err := registry.LoadConfig(fullPath)
	if err != nil {
		t.Fatalf("the example with its optional blocks uncommented doesn't parse: %v\n%s", err, full.String())
	}
	if fullCfg.Upstream == nil || fullCfg.TLS == nil {
		t.Errorf("uncommenting the optional blocks didn't enable them (upstream=%v tls=%v) — keep them as \"#   key: value\" lines", fullCfg.Upstream, fullCfg.TLS)
	}
}
