package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

func registryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "registry",
		Short: "Run a self-hosted mock pack registry",
		Long: `Run your own mock pack registry. Client verbs (publish, fetch, ...) talk to
any registry; these commands are for operating one.`,
	}
	cmd.AddCommand(registryServeCmd(), registryTokenCmd(), registryRemoveCmd())
	return cmd
}

// registryServeFlags are the `registry serve` flags that override or extend
// a registry.yaml.
type registryServeFlags struct {
	configPath, listen, storage, upstream, tokenEnv, logFormat, logLevel, metricsListen string
	private                                                                             bool
}

// config builds the server configuration: the --config file if given, with
// every flag the user actually set applied on top. changed reports whether
// a flag was set on the command line.
func (f registryServeFlags) config(changed func(name string) bool) (*registry.Config, error) {
	cfg := &registry.Config{}
	if f.configPath != "" {
		var err error
		if cfg, err = registry.LoadConfig(f.configPath); err != nil {
			return nil, err
		}
	}
	if changed("listen") || cfg.Listen == "" {
		cfg.Listen = f.listen
	}
	if changed("storage") || cfg.Storage == "" {
		cfg.Storage = f.storage
	}
	if changed("private") {
		cfg.Private = f.private
	}
	if changed("log-format") {
		cfg.LogFormat = f.logFormat
	}
	if changed("log-level") {
		cfg.LogLevel = f.logLevel
	}
	if changed("metrics-listen") {
		cfg.MetricsListen = f.metricsListen
	}
	if f.upstream != "" {
		// Only the URL: the config file's token_env, namespaces and the rest
		// of the upstream block stay as they are.
		if cfg.Upstream == nil {
			cfg.Upstream = &registry.UpstreamConfig{}
		}
		cfg.Upstream.URL = f.upstream
	}
	if f.tokenEnv != "" {
		cfg.Tokens = append(cfg.Tokens, registry.TokenConfig{Name: f.tokenEnv, Env: f.tokenEnv, Publish: []string{"*"}})
	}
	return cfg, nil
}

func registryServeCmd() *cobra.Command {
	var f registryServeFlags
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve a pack registry",
		Long: `Serve a pack registry: the /v1/packs read path, authenticated publishing,
search, and optionally a pull-through mirror of an upstream registry.

The storage directory holds exactly the files served under /v1/packs, so any
static file server pointed at it is also a (read-only) registry. The server
writes nowhere else, and only one registry process may use a storage directory
at a time (a second one refuses to start).

Configure with a registry.yaml (--config) and/or flags; a flag given on the
command line wins over the file. The most common fields:

  listen: ":5000"
  storage: /var/lib/mockly-registry  # relative paths: the working directory
  private: false                     # true: reads and search need a token too
  log_format: text                   # or json
  tokens:
    - name: ci
      sha256: <hex>                  # from "mockly registry token"
      publish: ["payments-team", "acme-*"]
    - name: admin
      env: REGISTRY_ADMIN_TOKEN
      publish: ["*"]
  upstream:                          # optional: pull-through mirror
    url: https://mockly-packs.dever.dk

Also served: GET /healthz (liveness) and GET /readyz (200 for as long as
packs can be served; its JSON body says whether publishes are accepted too).
GET /metrics (Prometheus) is served only where metrics_listen says: nowhere by
default, "main" for the registry's own listener, or an address such as ":9090"
for a listener of its own (which then serves /healthz and /readyz as well).

Limits, all in registry.yaml (see configs/registry.example.yaml):
max_connections, max_concurrent_uploads (and ..._per_token), max_upload_duration,
min_transfer_rate, min_free_bytes, max_storage_bytes, max_namespace_bytes,
max_versions_per_pack.

Tokens (inline and in tokens_file: their secrets, scopes, expiry and admin
flags) are reloaded without a restart on SIGHUP and when the config file's or
the tokens_file's content changes (checked every 30s). A configuration that
can't be used keeps the tokens in force; any other changed key is logged as
needing a restart and ignored. An env: token's secret is read from the
environment, which a running process can't be given anew: rotate it with a
sha256 token or tokens_file instead.

SIGTERM and SIGINT stop accepting connections, cut off uploads that are still
arriving (they are answered 503 and retried by the client) and give downloads
in progress shutdown_grace (default 30s) to finish. The exit status is 0.

Examples:
  mockly registry serve --storage ./registry --token-env REGISTRY_TOKEN
  mockly registry serve --config /etc/mockly/registry.yaml --log-format json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := f.config(cmd.Flags().Changed)
			if err != nil {
				return err
			}
			// Before anything is logged about the configuration: a config
			// that is wrong is reported as that, and nothing else.
			if err := cfg.Validate(); err != nil {
				return err
			}
			log, err := registry.NewLogger(*cfg, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			// The storage layer's warnings (a directory that could not be
			// fsynced, say) go to the same log, in the same format.
			pack.Warning = func(msg string) { log.Warn(msg) }
			if f.tokenEnv != "" {
				log.Info("--token-env: accepting the token held in this environment variable for publishing to every namespace; "+
					"it is named after the variable in logs and whoami", "env", f.tokenEnv, "token", f.tokenEnv, "publish", "*")
			}
			if len(cfg.Tokens) == 0 && cfg.TokensFile == "" {
				log.Warn("no tokens configured: the registry is read-only (nothing can publish)")
			}
			srv, err := registry.New(*cfg, log)
			if err != nil {
				return err
			}
			// Tokens are reloaded from the same sources, flags included.
			var watch []string
			if f.configPath != "" {
				watch = append(watch, f.configPath)
			}
			srv.WatchConfig(func() (*registry.Config, error) { return f.config(cmd.Flags().Changed) }, watch...)
			ctx, stop := signal.NotifyContext(commandContext(cmd), os.Interrupt, syscall.SIGTERM)
			defer stop()
			stopReload := reloadOnSignal(srv)
			defer stopReload()
			return srv.Run(ctx)
		},
	}
	cmd.Flags().StringVar(&f.configPath, "config", "", "Path to a registry.yaml")
	cmd.Flags().StringVar(&f.listen, "listen", registry.DefaultListen, "Address to listen on")
	cmd.Flags().StringVar(&f.storage, "storage", "./mockly-registry", "Directory to store packs in (relative to the working directory)")
	cmd.Flags().StringVar(&f.upstream, "upstream", "", "Mirror this upstream registry (e.g. https://mockly-packs.dever.dk); overrides upstream.url only")
	cmd.Flags().StringVar(&f.tokenEnv, "token-env", "", "Also accept the token in this env var for publishing to every namespace (the token is named after the variable)")
	cmd.Flags().BoolVar(&f.private, "private", false, "Require a token for reads and search too")
	cmd.Flags().StringVar(&f.logFormat, "log-format", "text", "Log format: text or json")
	cmd.Flags().StringVar(&f.logLevel, "log-level", "info", "Log level: debug, info, warn or error")
	cmd.Flags().StringVar(&f.metricsListen, "metrics-listen", "", `Where to serve /metrics: "main" (on --listen) or an address of its own such as ":9090"; not served by default`)
	return cmd
}

func registryTokenCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "token",
		Short: "Generate a new registry token and its sha256 for registry.yaml",
		Long: `Generate a random token. Give the token to the publisher (for
"mockly auth login" or MOCKLY_REGISTRY_TOKEN_<HOST>) and put only its sha256 in
registry.yaml, so the config never holds a usable credential.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			raw := make([]byte, 32)
			if _, err := rand.Read(raw); err != nil {
				return err
			}
			tok := "mkr_" + hex.EncodeToString(raw)
			sum := sha256.Sum256([]byte(tok))
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "token:  %s\nsha256: %s\n", tok, hex.EncodeToString(sum[:]))
			return nil
		},
	}
}
