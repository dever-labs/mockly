package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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
  --credential-helper <path> run a program for a fresh token when one is needed
                             (Docker credential-helper protocol: invoked as
                             "<path> get" with the host on stdin; prints
                             {"Secret": "..."} or the bare token). A name is
                             looked up on PATH; the absolute path is stored.

The credential is checked against the registry before it is stored, and
replaces any credential already stored for the host.

Examples:
  echo "$TOKEN" | mockly auth login registry.acme.internal --token-stdin
  mockly auth login registry.acme.internal --credential-helper /usr/local/bin/acme-token`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			host, err := registryHostArg(args[0])
			if err != nil {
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

			ctx, cancel := context.WithTimeout(commandContext(cmd), authCheckTimeout)
			defer cancel()

			sess := &pack.Session{CreatedAt: time.Now().UTC()}
			checkToken, what := "", "token"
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
				checkToken = sess.Token
			case token != "":
				sess.Token = strings.TrimSpace(token)
				if sess.Token == "" {
					return errors.New("--token is empty")
				}
				checkToken = sess.Token
			default:
				// Stored absolute, so the session works from any directory.
				abs, err := resolveHelper(helper)
				if err != nil {
					return err
				}
				sess.CredentialHelper = abs
				what = "token from credential helper " + abs
				if checkToken, err = pack.RunCredentialHelper(ctx, abs, host); err != nil {
					return err
				}
			}

			id, err := pack.NewClient().WhoAmI(ctx, host, checkToken)
			var status *pack.StatusError
			switch {
			case errors.Is(err, pack.ErrNoWhoAmI):
				fmt.Fprintf(out, "Note: %s can't verify tokens; storing it unchecked.\n", host)
			case errors.As(err, &status) && status.Status == http.StatusUnauthorized:
				return fmt.Errorf("not logged in: %s rejected by %s (%s)", what, host, status.Detail)
			case err != nil:
				return fmt.Errorf("not logged in: %w", err)
			}

			if err := pack.UpdateSessions(func(s *pack.Sessions) error {
				s.Set(host, sess)
				return nil
			}); err != nil {
				return err
			}
			if id != nil {
				fmt.Fprintf(out, "Logged in to %s as %s\n", host, id.Name)
				if len(id.Publish) > 0 {
					fmt.Fprintf(out, "  may publish to: %s\n", strings.Join(id.Publish, ", "))
				}
			} else {
				fmt.Fprintf(out, "Stored credential for %s\n", host)
			}
			if pack.TokenFromEnv(host) != "" {
				fmt.Fprintf(out, "Note: %s is set and takes precedence over this session.\n", pack.TokenEnvVar(host))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&token, "token", "", "Token to store (prefer --token-stdin)")
	cmd.Flags().BoolVar(&tokenStdin, "token-stdin", false, "Read the token from stdin")
	cmd.Flags().StringVar(&helper, "credential-helper", "", "Program that prints a token for the host (path, or a name on PATH)")
	return cmd
}

func authLogoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout <host>",
		Short: "Remove the stored credential for a registry host",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			host, err := registryHostArg(args[0])
			if err != nil {
				return err
			}
			had := false
			if err := pack.UpdateSessions(func(s *pack.Sessions) error {
				had = s.Delete(host)
				return nil
			}); err != nil {
				return err
			}
			if !had {
				return fmt.Errorf("not logged in to %s", host)
			}
			fmt.Fprintf(out, "Logged out of %s\n", host)
			if pack.TokenFromEnv(host) != "" {
				fmt.Fprintf(out, "Note: %s is still set and will keep being used.\n", pack.TokenEnvVar(host))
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
		Long: `List the registry hosts with a stored credential and check each against its
registry. When MOCKLY_REGISTRY_TOKEN_<HOST> is set for a host, that token is
the one mockly uses, so it is the one checked.

Exits non-zero if any checked credential is rejected or can't be checked
because of an error (use --offline to only list).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			sessions, err := pack.LoadSessions()
			if err != nil {
				if errors.Is(err, pack.ErrSessionsCorrupt) {
					return fmt.Errorf("%w — run `mockly auth login <host>` to replace it", err)
				}
				return err
			}
			hosts := sessions.Hosts()
			var envVars []string
			for _, kv := range os.Environ() {
				if name, value, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "MOCKLY_REGISTRY_TOKEN_") && strings.TrimSpace(value) != "" {
					envVars = append(envVars, name)
				}
			}
			if len(hosts) == 0 && len(envVars) == 0 {
				fmt.Fprintln(out, "Not logged in to any registry.")
				return nil
			}
			client := pack.NewClient()
			failed := 0
			for _, host := range hosts {
				sess := sessions.Sessions[host]
				kind := "token"
				if sess.CredentialHelper != "" {
					kind = "credential helper " + sess.CredentialHelper
				}
				fmt.Fprintf(out, "%s\n  %s, stored %s\n", host, kind, sess.CreatedAt.Format(time.DateOnly))
				envTok := pack.TokenFromEnv(host)
				checked := "stored " + kind
				if envTok != "" {
					checked = pack.TokenEnvVar(host)
					fmt.Fprintf(out, "  overridden by %s — that is the credential mockly uses and the one checked here\n", checked)
				}
				if offline {
					continue
				}
				ctx, cancel := context.WithTimeout(commandContext(cmd), authCheckTimeout)
				tok, err := envTok, error(nil)
				switch {
				case envTok != "":
				case sess.CredentialHelper != "":
					tok, err = pack.RunCredentialHelper(ctx, sess.CredentialHelper, host)
				default:
					tok = sess.Token
				}
				var id *pack.Identity
				if err == nil {
					id, err = client.WhoAmI(ctx, host, tok)
				}
				cancel()
				var status *pack.StatusError
				switch {
				case errors.Is(err, pack.ErrNoWhoAmI):
					fmt.Fprintln(out, "  can't be checked (registry has no whoami endpoint)")
				case errors.As(err, &status) && status.Status == http.StatusUnauthorized:
					failed++
					fmt.Fprintf(out, "  ✗ %s rejected by %s (%s)\n", checked, host, status.Detail)
				case err != nil:
					failed++
					fmt.Fprintf(out, "  ✗ %s: %v\n", checked, err)
				default:
					fmt.Fprintf(out, "  ✓ %s is valid, as %s\n", checked, id.Name)
				}
			}
			for _, v := range envVars {
				fmt.Fprintf(out, "env: %s is set\n", v)
			}
			if failed > 0 {
				return fmt.Errorf("%d of %d stored registry credential(s) failed the check", failed, len(hosts))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&offline, "offline", false, "Only list stored credentials; don't contact the registries")
	return cmd
}

// registryHostArg normalises and validates a host given on the command line
// (lower-case, no trailing dot), so login, logout and lookups agree on the
// session key.
func registryHostArg(arg string) (string, error) {
	host := pack.NormalizeHost(arg)
	if host == "" || strings.Contains(arg, "://") || pack.ValidateHost(host) != nil {
		return "", fmt.Errorf("%q is not a registry host — give host[:port] only, e.g. registry.acme.internal", arg)
	}
	return host, nil
}

// resolveHelper turns --credential-helper into the absolute path of an
// executable: a bare name is looked up on PATH, a relative path is resolved
// against the current directory.
func resolveHelper(helper string) (string, error) {
	found, err := exec.LookPath(helper)
	if err != nil {
		return "", fmt.Errorf("credential helper %q: %w", helper, err)
	}
	abs, err := filepath.Abs(found)
	if err != nil {
		return "", fmt.Errorf("credential helper %q: %w", helper, err)
	}
	return abs, nil
}

// commandContext is cmd's context, or Background when the command is run
// without one (cobra only sets it via ExecuteContext).
func commandContext(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}
