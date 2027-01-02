package registry_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/dever-labs/mockly/internal/registry"
)

// renderedEnv names a directory of `helm template` outputs of the
// mockly-registry chart (one *.yaml file per values file), which
// scripts/helm-check.sh writes and passes in. Without it the test is skipped.
const renderedEnv = "MOCKLY_HELM_RENDERED_DIR"

// TestHelmRenderedConfig loads the registry.yaml the Helm chart renders for
// each of its ci/ values files through the real loader, and starts a server
// from it, as TestExampleConfig does for configs/registry.example.yaml: the
// chart writes the config from its own templates, and the server rejects
// keys and values it doesn't know.
func TestHelmRenderedConfig(t *testing.T) {
	dir := os.Getenv(renderedEnv)
	if dir == "" {
		t.Skipf("%s is not set (scripts/helm-check.sh sets it)", renderedEnv)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("no rendered charts in %s", dir)
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			data := renderedConfigMapData(t, file)
			regYAML, ok := data["registry.yaml"]
			if !ok {
				t.Fatal("no ConfigMap with a registry.yaml")
			}
			tmp := t.TempDir()
			regPath := filepath.Join(tmp, "registry.yaml")
			if err := os.WriteFile(regPath, []byte(regYAML), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := registry.LoadConfig(regPath)
			if err != nil {
				t.Fatalf("the rendered registry.yaml doesn't load: %v\n%s", err, regYAML)
			}

			// The paths are the pod's: the tokens ConfigMap is mounted at
			// cfg.TokensFile, the volume at cfg.Storage.
			if cfg.TokensFile != "" {
				access, ok := data[filepath.Base(cfg.TokensFile)]
				if !ok {
					t.Fatalf("registry.yaml names tokens_file %s, but no ConfigMap has %s", cfg.TokensFile, filepath.Base(cfg.TokensFile))
				}
				cfg.TokensFile = filepath.Join(tmp, "access.yaml")
				if err := os.WriteFile(cfg.TokensFile, []byte(access), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if _, ok := data["access.yaml"]; ok {
				t.Error("a tokens ConfigMap is rendered, but registry.yaml has no tokens_file")
			}
			if cfg.Storage == "" {
				t.Fatal("the rendered registry.yaml has no storage")
			}
			cfg.Storage = t.TempDir()

			// Tokens and the upstream token read from the environment (the
			// chart's envFromSecret) must be set for the server to start.
			for _, tc := range cfg.Tokens {
				if tc.Env != "" {
					t.Setenv(tc.Env, "rendered-secret-for-"+tc.Name)
				}
			}
			if cfg.Upstream != nil && cfg.Upstream.TokenEnv != "" {
				t.Setenv(cfg.Upstream.TokenEnv, "rendered-upstream-secret")
			}
			if cfg.MetricsListen != "" && cfg.MetricsListen != registry.MetricsOnMain {
				cfg.MetricsListen = "127.0.0.1:0"
			}
			srv, err := registry.New(*cfg, nil)
			if err != nil {
				t.Fatalf("the rendered registry.yaml doesn't start a server: %v\n%s", err, regYAML)
			}
			srv.Close()
		})
	}
}

// renderedConfigMapData returns the data of every ConfigMap in a rendered
// chart, merged by key.
func renderedConfigMapData(t *testing.T, file string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(file) //nolint:gosec // a path the test was given
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]string{}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var doc struct {
			Kind string            `yaml:"kind"`
			Data map[string]string `yaml:"data"`
		}
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("parsing %s: %v", file, err)
		}
		if doc.Kind != "ConfigMap" {
			continue
		}
		for k, v := range doc.Data {
			if _, dup := data[k]; dup {
				t.Fatalf("two ConfigMaps have %s", k)
			}
			data[k] = v
		}
	}
	return data
}
