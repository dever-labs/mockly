package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/pack"
)

// authCheckTimeout bounds the token checks the auth commands make.
const authCheckTimeout = 15 * time.Second

func authCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Manage credentials for restricted pack registries",
		Long: `Public registries need no setup. A restricted registry needs a credential,
stored per host on this machine (~/.mockly/sessions.json, owner-only) — never in
mockly.yaml or mockly.lock.

The MOCKLY_REGISTRY_TOKEN_<HOST> env var always takes precedence over a stored
session, so CI runners can skip "auth login" entirely.`,
	}
	cmd.AddCommand(authLoginCmd(), authLogoutCmd(), authStatusCmd())
	return cmd
}

func authLoginCmd() *cobra.Command {
	var token, helper string
	var tokenStdin bool
	cmd := &cobra.Command{
		Use:   "login <host>",
		Short: "Store a credential for a registry host",
		Long: `Store a credential for a registry host. Give exactly one of:

  --token-stdin              read the token from stdin (keeps it out of shell
                             history and the process list)
  --token <TOKEN>            pass the token as an argument
  --credential-helper <path> run a program for a fresh token on every use
                             (Docker credential-helper protocol: invoked as
                             "<path> get" with the host on stdin; prints
                             {"Secret": "..."} or the bare token)

The credential is checked against the registry before it is stored.

Examples:
  echo "$TOKEN" | mockly auth login registry.acme.internal --token-stdin
  mockly auth login registry.acme.internal --credential-helper /usr/local/bin/acme-token`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host := args[0]
			if err := validateHost(host); err != nil {
				return err
			}
			set := 0
			for _, b := range []bool{token != "", tokenStdin, helper != ""} {
				if b {
					set++
				}
			}
			if set != 1 {
				return errors.New("give exactly one of --token-stdin, --token or --credential-helper (interactive and browser login aren't supported yet)")
			}

			sess := &pack.Session{CreatedAt: time.Now().UTC()}
			switch {
			case tokenStdin:
				data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 64<<10))
				if err != nil {
					return err
				}
				sess.Token = strings.TrimSpace(string(data))
				if sess.Token == "" {
					return errors.New("no token on stdin")
				}
			case token != "":
				sess.Token = token
			default:
				sess.CredentialHelper = helper
			}

			checkToken := sess.Token
			if sess.CredentialHelper != "" {
				t, err := pack.RunCredentialHelper(cmd.Context(), sess.CredentialHelper, host)
				if err != nil {
					return err
				}
				checkToken = t
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), authCheckTimeout)
			defer cancel()
			id, err := pack.NewClient().WhoAmI(ctx, host, checkToken)
			switch {
			case errors.Is(err, pack.ErrNoWhoAmI):
				fmt.Printf("Note: %s can't verify tokens; storing it unchecked.\n", host)
			case err != nil:
				return fmt.Errorf("not logged in: %w", err)
			}

			sessions, err := pack.LoadSessions()
			if err != nil {
				return err
			}
			sessions.Sessions[host] = sess
			if err := sessions.Save(); err != nil {
				return err
			}
			if id != nil {
				fmt.Printf("Logged in to %s as %s\n", host, id.Name)
				if len(id.Publish) > 0 {
					fmt.Printf("  may publish to: %s\n", strings.Join(id.Publish, ", "))
				}
			} else {
				fmt.Printf("Stored credential for %s\n", host)
			}
			if os.Getenv(pack.TokenEnvVar(host)) != "" {
				fmt.Printf("Note: %s is set and takes precedence over this session.\n", pack.TokenEnvVar(host))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&token, "token", "", "Token to store (prefer --token-stdin)")
	cmd.Flags().BoolVar(&tokenStdin, "token-stdin", false, "Read the token from stdin")
	cmd.Flags().StringVar(&helper, "credential-helper", "", "Program that prints a token for the host")
	return cmd
}

func authLogoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout <host>",
		Short: "Remove the stored credential for a registry host",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			host := args[0]
			sessions, err := pack.LoadSessions()
			if err != nil {
				return err
			}
			if _, ok := sessions.Sessions[host]; !ok {
				return fmt.Errorf("not logged in to %s", host)
			}
			delete(sessions.Sessions, host)
			if err := sessions.Save(); err != nil {
				return err
			}
			fmt.Printf("Logged out of %s\n", host)
			if os.Getenv(pack.TokenEnvVar(host)) != "" {
				fmt.Printf("Note: %s is still set and will keep being used.\n", pack.TokenEnvVar(host))
			}
			return nil
		},
	}
}

func authStatusCmd() *cobra.Command {
	var offline bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "List registry hosts with stored credentials and check them",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			sessions, err := pack.LoadSessions()
			if err != nil {
				return err
			}
			hosts := sessions.Hosts()
			var envVars []string
			for _, kv := range os.Environ() {
				if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "MOCKLY_REGISTRY_TOKEN_") {
					envVars = append(envVars, name)
				}
			}
			if len(hosts) == 0 && len(envVars) == 0 {
				fmt.Println("Not logged in to any registry.")
				return nil
			}
			client := pack.NewClient()
			for _, host := range hosts {
				sess := sessions.Sessions[host]
				kind := "token"
				if sess.CredentialHelper != "" {
					kind = "credential helper " + sess.CredentialHelper
				}
				fmt.Printf("%s\n  %s, stored %s\n", host, kind, sess.CreatedAt.Format(time.DateOnly))
				if os.Getenv(pack.TokenEnvVar(host)) != "" {
					fmt.Printf("  overridden by %s\n", pack.TokenEnvVar(host))
				}
				if offline {
					continue
				}
				ctx, cancel := context.WithTimeout(cmd.Context(), authCheckTimeout)
				id, err := client.WhoAmI(ctx, host, "")
				cancel()
				switch {
				case errors.Is(err, pack.ErrNoWhoAmI):
					fmt.Println("  can't be checked (registry has no whoami endpoint)")
				case err != nil:
					fmt.Printf("  ✗ %v\n", err)
				default:
					fmt.Printf("  ✓ valid, as %s\n", id.Name)
				}
			}
			for _, v := range envVars {
				fmt.Printf("env: %s is set\n", v)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&offline, "offline", false, "Only list stored credentials; don't contact the registries")
	return cmd
}

// validateHost rejects things that are clearly not a registry host[:port].
func validateHost(host string) error {
	if host == "" || strings.ContainsAny(host, "/ \t") || strings.Contains(host, "://") {
		return fmt.Errorf("%q is not a registry host — give host[:port] only, e.g. registry.acme.internal", host)
	}
	return nil
}
