package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/registry"
)

// serveConfig resolves `registry serve` flags the way the command does.
func serveConfig(t *testing.T, args ...string) (*registry.Config, error) {
	t.Helper()
	cmd := registryServeCmd()
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatal(err)
	}
	flags := cmd.Flags()
	var f registryServeFlags
	f.configPath, _ = flags.GetString("config")
	f.listen, _ = flags.GetString("listen")
	f.storage, _ = flags.GetString("storage")
	f.upstream, _ = flags.GetString("upstream")
	f.tokenEnv, _ = flags.GetString("token-env")
	f.logFormat, _ = flags.GetString("log-format")
	f.logLevel, _ = flags.GetString("log-level")
	f.metricsListen, _ = flags.GetString("metrics-listen")
	f.private, _ = flags.GetBool("private")
	return f.config(flags.Changed)
}

func TestRegistryServeConfigMerging(t *testing.T) {
	file := filepath.Join(t.TempDir(), "registry.yaml")
	writeTestFile(t, file, `
listen: "127.0.0.1:7000"
storage: /srv/packs
private: true
log_format: json
log_level: warn
trust_proxy: true
shutdown_grace: 45s
metrics_listen: "127.0.0.1:7001"
upstream:
  url: https://upstream.example
  token_env: UPSTREAM_TOKEN
  namespaces: ["team", "vendor-*"]
  allow_anonymous_proxy: true
  index_ttl: 5m
tokens:
  - name: ci
    env: CI_TOKEN
    publish: ["team"]
`)

	// No config file: flag defaults.
	cfg, err := serveConfig(t)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != registry.DefaultListen || cfg.Storage != "./mockly-registry" || cfg.Private || cfg.Upstream != nil || len(cfg.Tokens) != 0 {
		t.Errorf("defaults = %+v", cfg)
	}

	// Config file alone: flag defaults don't override it.
	cfg, err = serveConfig(t, "--config", file)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:7000" || cfg.Storage != "/srv/packs" || !cfg.Private || cfg.LogFormat != "json" || cfg.LogLevel != "warn" ||
		!cfg.TrustProxy || cfg.ShutdownGrace != 45*time.Second || cfg.MetricsListen != "127.0.0.1:7001" {
		t.Errorf("file values lost: %+v", cfg)
	}
	if up := cfg.Upstream; up == nil || up.URL != "https://upstream.example" || up.TokenEnv != "UPSTREAM_TOKEN" ||
		strings.Join(up.Namespaces, ",") != "team,vendor-*" || !up.AllowAnonymousProxy || up.IndexTTL != 5*time.Minute {
		t.Errorf("upstream from file = %+v", cfg.Upstream)
	}

	// Flags given on the command line win.
	cfg, err = serveConfig(t, "--config", file, "--listen", ":9999", "--storage", "/other", "--private=false", "--log-format", "text", "--log-level", "debug")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":9999" || cfg.Storage != "/other" || cfg.Private || cfg.LogFormat != "text" || cfg.LogLevel != "debug" {
		t.Errorf("flags didn't override the file: %+v", cfg)
	}

	// --upstream replaces only the URL. It used to replace the whole block,
	// silently dropping token_env (and so going anonymous upstream).
	cfg, err = serveConfig(t, "--config", file, "--upstream", "https://other.example")
	if err != nil {
		t.Fatal(err)
	}
	if up := cfg.Upstream; up.URL != "https://other.example" || up.TokenEnv != "UPSTREAM_TOKEN" ||
		len(up.Namespaces) != 2 || !up.AllowAnonymousProxy || up.IndexTTL != 5*time.Minute {
		t.Errorf("--upstream dropped the rest of the upstream block: %+v", up)
	}
	cfg, err = serveConfig(t, "--upstream", "https://other.example")
	if err != nil || cfg.Upstream == nil || cfg.Upstream.URL != "https://other.example" {
		t.Errorf("--upstream without a config file: %+v, %v", cfg.Upstream, err)
	}

	// --token-env adds a publish-everything token named after the variable.
	cfg, err = serveConfig(t, "--config", file, "--token-env", "ADMIN_TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Tokens) != 2 || cfg.Tokens[0].Name != "ci" {
		t.Fatalf("tokens = %+v", cfg.Tokens)
	}
	if got := cfg.Tokens[1]; got.Name != "ADMIN_TOKEN" || got.Env != "ADMIN_TOKEN" || strings.Join(got.Publish, ",") != "*" {
		t.Errorf("--token-env token = %+v", got)
	}

	// --metrics-listen: off unless asked for, and the flag wins over the file.
	if cfg, err := serveConfig(t); err != nil || cfg.MetricsListen != "" {
		t.Errorf("metrics_listen without a flag or a file: %q, %v; want none (metrics are not served)", cfg.MetricsListen, err)
	}
	if cfg, err := serveConfig(t, "--config", file); err != nil || cfg.MetricsListen != "127.0.0.1:7001" {
		t.Errorf("metrics_listen from the file: %q, %v", cfg.MetricsListen, err)
	}
	for _, value := range []string{"main", ":9090"} {
		if cfg, err := serveConfig(t, "--config", file, "--metrics-listen", value); err != nil || cfg.MetricsListen != value {
			t.Errorf("--metrics-listen %s over the file: %q, %v", value, cfg.MetricsListen, err)
		}
	}
	// The limits come from the file alone.
	writeTestFile(t, file, "storage: /x\nmax_connections: 64\nmax_concurrent_uploads: 3\nmax_concurrent_uploads_per_token: 1\nmax_upload_duration: 90s\nmin_free_bytes: 1Gi\nmax_versions_per_pack: 50\n")
	if cfg, err := serveConfig(t, "--config", file); err != nil || cfg.MaxConnections != 64 || cfg.MaxConcurrentUploads != 3 || cfg.MaxConcurrentUploadsPerToken != 1 ||
		cfg.MaxUploadDuration != 90*time.Second || cfg.MinFreeBytes != 1<<30 || cfg.MaxVersionsPerPack != 50 {
		t.Errorf("limits from the file: %+v, %v", cfg, err)
	}

	// A bad file is an error, not an empty config.
	writeTestFile(t, file, "storage: /x\nno_such_key: 1\n")
	if _, err := serveConfig(t, "--config", file); err == nil {
		t.Error("a config file with an unknown key was accepted")
	}
	if _, err := serveConfig(t, "--config", filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Error("a missing config file was accepted")
	}
}

func TestRegistryToken(t *testing.T) {
	out, err := runCmd(t, registryTokenCmd(), "")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`^token:  (mkr_[0-9a-f]{64})\nsha256: ([0-9a-f]{64})\n$`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("output:\n%s", out)
	}
	sum := sha256.Sum256([]byte(m[1]))
	if hex.EncodeToString(sum[:]) != m[2] {
		t.Fatal("the printed sha256 is not the token's")
	}
	if again, _ := runCmd(t, registryTokenCmd(), ""); again == out {
		t.Fatal("two runs printed the same token")
	}

	// The pair works: the sha256 in a config accepts the token.
	srv, err := registry.New(registry.Config{
		Storage: t.TempDir(),
		Tokens:  []registry.TokenConfig{{Name: "generated", SHA256: m[2], Publish: []string{"*"}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodGet, "/v1/auth/whoami", nil)
	req.Header.Set("Authorization", "Bearer "+m[1])
	rec := newRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.status != http.StatusOK || !strings.Contains(rec.body.String(), `"generated"`) {
		t.Fatalf("whoami with the generated token: %d %s", rec.status, rec.body.String())
	}
}

// recorder is a minimal http.ResponseWriter.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newRecorder() *recorder { return &recorder{header: http.Header{}, status: http.StatusOK} }

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) WriteHeader(status int)      { r.status = status }
func (r *recorder) Write(p []byte) (int, error) { return r.body.Write(p) }

func TestRegistryServeRejectsBadSettings(t *testing.T) {
	for name, args := range map[string][]string{
		"log format":     {"--storage", t.TempDir(), "--log-format", "xml"},
		"log level":      {"--storage", t.TempDir(), "--log-level", "loud"},
		"empty token":    {"--storage", t.TempDir(), "--token-env", "NO_SUCH_TOKEN_VARIABLE"},
		"upstream url":   {"--storage", t.TempDir(), "--upstream", "not a url"},
		"extra argument": {"--storage", t.TempDir(), "extra"},
	} {
		if out, err := runCmd(t, registryServeCmd(), "", args...); err == nil {
			t.Errorf("%s: serve started\n%s", name, out)
		}
	}
}
