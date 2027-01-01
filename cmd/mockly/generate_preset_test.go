package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/presets"
)

// loadGenerated loads a config mockly generate wrote and checks it is valid,
// as "mockly start" would.
func loadGenerated(t *testing.T, path string) *config.Config {
	t.Helper()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("the generated %s does not load: %v\n%s", path, err, readFile(t, path))
	}
	if errs := config.Validate(cfg); len(errs) > 0 {
		t.Fatalf("the generated %s does not validate: %v", path, errs)
	}
	return cfg
}

// An OpenAPI spec becomes HTTP mocks, on --http-port, in the default output
// file when -o is not given; the file round-trips through config.Load.
func TestGenerateFromOpenAPI(t *testing.T) {
	spec, err := filepath.Abs("../../internal/openapi/testdata/petstore.yaml")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())

	code, stdout, stderr := runCLI(t, "generate", spec, "--http-port", "8181")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "-> mockly.generated.yaml") || !strings.Contains(stdout, "mockly start -c mockly.generated.yaml") {
		t.Fatalf("stdout = %q, want the default output file named", stdout)
	}
	cfg := loadGenerated(t, "mockly.generated.yaml")
	if cfg.Protocols.HTTP == nil || !cfg.Protocols.HTTP.Enabled || cfg.Protocols.HTTP.Port != 8181 {
		t.Fatalf("http = %+v, want enabled on --http-port 8181", cfg.Protocols.HTTP)
	}
	if len(cfg.Protocols.HTTP.Mocks) != 4 || cfg.Protocols.Kafka != nil {
		t.Fatalf("got %d HTTP mocks (kafka %v), want the petstore's 4 operations only", len(cfg.Protocols.HTTP.Mocks), cfg.Protocols.Kafka)
	}
	// A generated config must not set the deprecated mockly.ui.port.
	if cfg.Mockly.UI.Port != 0 || strings.Contains(readFile(t, "mockly.generated.yaml"), "ui:\n    enabled: false\n    port") {
		t.Fatalf("generated config sets mockly.ui.port %d", cfg.Mockly.UI.Port)
	}
}

// An AsyncAPI spec is detected as such (not parsed as OpenAPI) and becomes
// mocks of its servers' protocol; -o names the output.
func TestGenerateFromAsyncAPI(t *testing.T) {
	out := filepath.Join(t.TempDir(), "async.yaml")
	code, stdout, stderr := runCLI(t, "generate", "../../internal/asyncapi/testdata/kafka-v2.yaml", "-o", out)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "-> "+out) {
		t.Fatalf("stdout = %q, want %s named", stdout, out)
	}
	cfg := loadGenerated(t, out)
	if cfg.Protocols.Kafka == nil || len(cfg.Protocols.Kafka.Mocks) == 0 {
		t.Fatalf("kafka = %+v, want Kafka mocks from the AsyncAPI spec", cfg.Protocols.Kafka)
	}
	if cfg.Protocols.HTTP != nil {
		t.Fatalf("an AsyncAPI spec produced an HTTP config: %+v", cfg.Protocols.HTTP)
	}
}

// A spec no mock can be derived from, or one that isn't there, fails
// without writing anything.
func TestGenerateFailures(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.yaml")
	writeTestFile(t, empty, "openapi: 3.0.3\ninfo: {title: t, version: \"1\"}\npaths: {}\n")
	for _, spec := range []string{empty, filepath.Join(dir, "missing.yaml")} {
		out := filepath.Join(dir, "out.yaml")
		code, _, stderr := runCLI(t, "generate", spec, "-o", out)
		if code != 1 || !strings.HasPrefix(stderr, "Error: ") {
			t.Errorf("generate %s: exit %d, stderr %q, want exit 1", spec, code, stderr)
		}
		if _, err := os.Stat(out); err == nil {
			t.Errorf("generate %s wrote %s", spec, out)
		}
	}
}

func TestPresetListAndShow(t *testing.T) {
	code, stdout, stderr := runCLI(t, "preset", "list")
	if code != 0 {
		t.Fatalf("preset list: exit %d, stderr %q", code, stderr)
	}
	for _, p := range presets.All {
		if !strings.Contains(stdout, p.Name) || !strings.Contains(stdout, p.Description) {
			t.Errorf("preset list does not show %s", p.Name)
		}
	}

	want, err := presets.Read("stripe")
	if err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = runCLI(t, "preset", "show", "stripe")
	if code != 0 || strings.TrimSuffix(stdout, "\n") != string(want) {
		t.Fatalf("preset show stripe: exit %d, stderr %q, want the preset's YAML", code, stderr)
	}
	if code, _, stderr := runCLI(t, "preset", "show", "no-such-preset"); code != 1 || !strings.Contains(stderr, `unknown preset "no-such-preset"`) {
		t.Fatalf("preset show of an unknown preset: exit %d, stderr %q", code, stderr)
	}
}

// Every bundled preset loads, validates and sets no deprecated
// mockly.ui.port; --http-port/--api-port replace its ports.
func TestPresetConfig(t *testing.T) {
	for _, p := range presets.All {
		cfg, err := presetConfig(p.Name, 0, 0)
		if err != nil {
			t.Fatalf("%s: %v", p.Name, err)
		}
		if errs := config.Validate(cfg); len(errs) > 0 {
			t.Errorf("%s does not validate: %v", p.Name, errs)
		}
		if cfg.Mockly.UI.Port != 0 {
			t.Errorf("%s sets the deprecated mockly.ui.port", p.Name)
		}
	}

	cfg, err := presetConfig("stripe", 9000, 9095)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Protocols.HTTP.Port != 9000 || cfg.Mockly.API.Port != 9095 {
		t.Fatalf("http port %d, api port %d, want 9000 and 9095", cfg.Protocols.HTTP.Port, cfg.Mockly.API.Port)
	}
	def, err := presetConfig("stripe", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if def.Protocols.HTTP.Port == 9000 || def.Mockly.API.Port != 9091 {
		t.Fatalf("without overrides: http port %d, api port %d", def.Protocols.HTTP.Port, def.Mockly.API.Port)
	}

	if code, _, stderr := runCLI(t, "preset", "use", "no-such-preset", "--http-port", "9000"); code != 1 || !strings.Contains(stderr, `unknown preset "no-such-preset"`) {
		t.Fatalf("preset use of an unknown preset: exit %d, stderr %q", code, stderr)
	}
}

// mockly.ui.port and --ui-port are deprecated: accepted, ignored, and
// warned about.
func TestDeprecatedUIPortWarns(t *testing.T) {
	dir := t.TempDir()
	withUIPort := filepath.Join(dir, "mockly.yaml")
	writeTestFile(t, withUIPort, "mockly:\n  ui: {enabled: true, port: 9191}\n  api: {port: 9292}\n")
	code, _, stderr := runCLI(t, "config", "validate", withUIPort)
	if code != 0 || !strings.Contains(stderr, "mockly.ui.port (9191) is deprecated and ignored") || !strings.Contains(stderr, "9292") {
		t.Fatalf("config validate: exit %d, stderr %q, want the deprecation warning", code, stderr)
	}

	without := filepath.Join(dir, "plain.yaml")
	writeTestFile(t, without, "mockly:\n  api: {port: 9292}\n")
	if code, _, stderr := runCLI(t, "config", "validate", without); code != 0 || strings.Contains(stderr, "deprecated") {
		t.Fatalf("config validate without ui.port: exit %d, stderr %q", code, stderr)
	}
}

// A freshly scaffolded pack validates without a single warning — the stub
// entrypoint used to set the deprecated mockly.ui.port.
func TestNewPackValidatesWithoutWarnings(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pack")
	if code, _, stderr := runCLI(t, "new", dir); code != 0 {
		t.Fatalf("mockly new: exit %d, stderr %q", code, stderr)
	}
	code, stdout, stderr := runCLI(t, "config", "validate", filepath.Join(dir, "mockly.yaml"))
	if code != 0 || stderr != "" || !strings.Contains(stdout, "valid") {
		t.Fatalf("config validate of the scaffold: exit %d, stdout %q, stderr %q, want valid with no warnings", code, stdout, stderr)
	}
}
