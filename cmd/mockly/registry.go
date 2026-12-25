package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/registry"
)

func registryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "registry",
		Short: "Run a self-hosted mock pack registry",
		Long: `Run your own mock pack registry. Client verbs (publish, fetch, ...) talk to
any registry; these commands are for operating one.`,
	}
	cmd.AddCommand(registryServeCmd(), registryTokenCmd())
	return cmd
}

func registryServeCmd() *cobra.Command {
	var configPath, listen, storage, upstream, tokenEnv string
	var private bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve a pack registry",
		Long: `Serve a pack registry: the /v1/packs read path, authenticated publishing,
search, and optionally a pull-through mirror of an upstream registry.

The storage directory holds exactly the files served under /v1/packs, so any
static file server pointed at it is also a (read-only) registry.

Configure with a registry.yaml (--config) and/or flags; flags win:

  listen: ":5000"
  storage: /var/lib/mockly-registry
  private: false              # true: reads and search need a token too
  upstream:                   # optional: pull-through mirror
    url: https://mockly-packs.dever.dk
  tokens:
    - name: ci
      sha256: <hex>           # from "mockly registry token"
      publish: ["payments-team", "acme-*"]
    - name: admin
      env: REGISTRY_ADMIN_TOKEN
      publish: ["*"]

Examples:
  mockly registry serve --storage ./registry --token-env REGISTRY_TOKEN
  mockly registry serve --config /etc/mockly/registry.yaml`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := &registry.Config{}
			if configPath != "" {
				var err error
				if cfg, err = registry.LoadConfig(configPath); err != nil {
					return err
				}
			}
			flags := cmd.Flags()
			if flags.Changed("listen") || cfg.Listen == "" {
				cfg.Listen = listen
			}
			if flags.Changed("storage") || cfg.Storage == "" {
				cfg.Storage = storage
			}
			if flags.Changed("private") {
				cfg.Private = private
			}
			if upstream != "" {
				cfg.Upstream = &registry.UpstreamConfig{URL: upstream}
			}
			if tokenEnv != "" {
				cfg.Tokens = append(cfg.Tokens, registry.TokenConfig{Name: tokenEnv, Env: tokenEnv, Publish: []string{"*"}})
			}

			log := slog.New(slog.NewTextHandler(os.Stderr, nil))
			if len(cfg.Tokens) == 0 {
				log.Warn("no tokens configured: the registry is read-only (nothing can publish)")
			}
			srv, err := registry.New(*cfg, log)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return srv.Run(ctx)
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "Path to a registry.yaml")
	cmd.Flags().StringVar(&listen, "listen", registry.DefaultListen, "Address to listen on")
	cmd.Flags().StringVar(&storage, "storage", "./mockly-registry", "Directory to store packs in")
	cmd.Flags().StringVar(&upstream, "upstream", "", "Mirror this upstream registry (e.g. https://mockly-packs.dever.dk)")
	cmd.Flags().StringVar(&tokenEnv, "token-env", "", "Accept the token in this env var for publishing to every namespace")
	cmd.Flags().BoolVar(&private, "private", false, "Require a token for reads and search too")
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
			fmt.Printf("token:  %s\nsha256: %s\n", tok, hex.EncodeToString(sum[:]))
			return nil
		},
	}
}
