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
	"sort"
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

A token in the environment always takes precedence over a stored session, so
CI runners can skip "auth login" entirely. The variable is
MOCKLY_REGISTRY_TOKEN_ followed by the host in upper case with "." written
as "_", "-" as "__" and the ":" before a port as "___":

  mockly-packs.dever.dk    MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK
  registry.acme.internal   MOCKLY_REGISTRY_TOKEN_REGISTRY_ACME_INTERNAL
  localhost:5000           MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000

"mockly auth status" lists the variables that are set and the host each one
is for.`,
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
				return usageErrorf(cmd, "give exactly one of --token-stdin, --token or --credential-helper (interactive and browser login aren't supported yet)")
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
				_, _ = fmt.Fprintf(out, "Note: %s can't verify tokens; storing it unchecked.\n", host)
			case errors.As(err, &status) && status.Status == http.StatusUnauthorized:
				return fmt.Errorf("not logged in: %s rejected by %s (%s)", what, host, status.Detail)
			case err != nil:
				return fmt.Errorf("not logged in: %w", err)
			}

			if err := pack.UpdateSessions(func(s *pack.Sessions) error {
				s.Set(host, sess)
				return nil
			}); err != nil {
				return sessionStoreError(err)
			}
			if id != nil {
				_, _ = fmt.Fprintf(out, "Logged in to %s as %s\n", host, id.Name)
				if len(id.Publish) > 0 {
					_, _ = fmt.Fprintf(out, "  may publish to: %s\n", strings.Join(id.Publish, ", "))
				}
				printIdentityScopes(out, id, time.Now())
			} else {
				_, _ = fmt.Fprintf(out, "Stored credential for %s\n", host)
			}
			if pack.TokenFromEnv(host) != "" {
				_, _ = fmt.Fprintf(out, "Note: %s is set and takes precedence over this session.\n", pack.TokenEnvVar(host))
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
				return sessionStoreError(err)
			}
			if !had {
				return fmt.Errorf("not logged in to %s", host)
			}
			_, _ = fmt.Fprintf(out, "Logged out of %s\n", host)
			if pack.TokenFromEnv(host) != "" {
				_, _ = fmt.Fprintf(out, "Note: %s is still set and will keep being used.\n", pack.TokenEnvVar(host))
			}
			return nil
		},
	}
}

// printIdentityScopes prints what whoami says a token may do beyond
// publishing: what it may read, whether it is an admin token, and when it
// expires.
func printIdentityScopes(out io.Writer, id *pack.Identity, now time.Time) {
	if id.Read != nil {
		read := append(append([]string{}, id.Publish...), id.Read...)
		if len(read) == 0 {
			_, _ = fmt.Fprintln(out, "  may read: no namespace")
		} else {
			_, _ = fmt.Fprintf(out, "  may read: %s\n", strings.Join(read, ", "))
		}
	}
	if id.Admin {
		_, _ = fmt.Fprintln(out, "  admin: yes")
	}
	if id.Expires != nil {
		_, _ = fmt.Fprintf(out, "  %s\n", expiryText(*id.Expires, now))
	}
}

// expiryText says when a token expires, and how soon.
func expiryText(at, now time.Time) string {
	when := at.UTC().Format(time.RFC3339)
	left := at.Sub(now)
	switch {
	case left <= 0:
		return "expired " + when
	case left < 48*time.Hour:
		return fmt.Sprintf("expires %s (in %s)", when, left.Round(time.Minute))
	}
	return fmt.Sprintf("expires %s (in %d days)", when, int(left.Hours()/24))
}

// sessionStoreError adds, to a failure to use the session store, what the
// person can do about it.
func sessionStoreError(err error) error {
	switch {
	case errors.Is(err, pack.ErrSessionsVersion):
		return fmt.Errorf("%w (nothing was changed)", err)
	case errors.Is(err, pack.ErrSessionsCorrupt):
		return fmt.Errorf("%w — run `mockly auth login <host>` to replace it (the damaged file is kept as a copy)", err)
	}
	return err
}

// Exit codes of `mockly auth status`, beyond 0 (every credential checked is
// valid) and 1 (anything else that goes wrong).
const (
	// exitAuthRejected: a registry rejected at least one credential.
	exitAuthRejected = 1
	// exitAuthUnchecked: no credential was rejected, but at least one could
	// not be checked (the registry was unreachable, a credential helper
	// failed): nothing is known to be wrong, and nothing is known to work.
	exitAuthUnchecked = 2
)

// credential is one registry host `auth status` reports on, with whatever
// applies to it: a stored session, a token in the environment, or both (the
// environment wins, as it does for every other command).
type credential struct {
	host    string
	session *pack.Session
	envVar  string // set, and holding a token
}

// credentials lists every host that has a credential of either kind, sorted
// by host, and the MOCKLY_REGISTRY_TOKEN_* variables that are set but are
// not the variable of any registry host.
func credentials(sessions *pack.Sessions, environ []string) (creds []credential, strays []string) {
	byHost := map[string]*credential{}
	entry := func(host string) *credential {
		if byHost[host] == nil {
			byHost[host] = &credential{host: host}
		}
		return byHost[host]
	}
	for _, host := range sessions.Hosts() {
		entry(host).session = sessions.Sessions[host]
	}
	for _, kv := range environ {
		name, value, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, "MOCKLY_REGISTRY_TOKEN_") || strings.TrimSpace(value) == "" {
			continue
		}
		host, err := pack.HostFromTokenEnvVar(name)
		if err != nil {
			strays = append(strays, name)
			continue
		}
		entry(host).envVar = name
	}
	for _, c := range byHost {
		creds = append(creds, *c)
	}
	sort.Slice(creds, func(i, j int) bool { return creds[i].host < creds[j].host })
	sort.Strings(strays)
	return creds, strays
}

func authStatusCmd() *cobra.Command {
	var offline bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "List the registry credentials mockly would use and check them",
		Long: `List every registry host mockly has a credential for — a stored session, a
MOCKLY_REGISTRY_TOKEN_<HOST> variable in the environment, or both — and check
each against its registry. Where both exist the variable is the one mockly
uses, so it is the one checked.

Exit status:
  0  every credential was accepted by its registry (or --offline)
  1  at least one credential was rejected (the registry answered 401)
  2  none was rejected, but at least one could not be checked (the registry
     could not be reached, or a credential helper failed)`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			sessions, err := pack.LoadSessions()
			if err != nil {
				return sessionStoreError(err)
			}
			creds, strays := credentials(sessions, os.Environ())
			for _, name := range strays {
				if host, envVar, ok := pack.GuessTokenEnvHost(name); ok {
					_, _ = fmt.Fprintf(out, "%s is set but does not name a registry host, so mockly ignores it; the variable for host %s is %s\n", name, host, envVar)
					continue
				}
				_, _ = fmt.Fprintf(out, "%s is set but does not name a registry host, so mockly ignores it\n  (the variable for a host is %s<HOST> with \".\" as \"_\", \"-\" as \"__\" and \":\" as \"___\")\n", name, "MOCKLY_REGISTRY_TOKEN_")
			}
			if len(creds) == 0 {
				_, _ = fmt.Fprintln(out, "Not logged in to any registry.")
				return nil
			}
			client := pack.NewClient()
			rejected, unchecked := 0, 0
			for _, c := range creds {
				_, _ = fmt.Fprintln(out, c.host)
				kind := ""
				if c.session != nil {
					kind = "token"
					if c.session.CredentialHelper != "" {
						kind = "credential helper " + c.session.CredentialHelper
					}
					_, _ = fmt.Fprintf(out, "  %s, stored %s\n", kind, c.session.CreatedAt.Format(time.DateOnly))
				}
				checked := "stored " + kind
				if c.envVar != "" {
					checked = c.envVar
					if c.session != nil {
						_, _ = fmt.Fprintf(out, "  overridden by %s — that is the credential mockly uses and the one checked here\n", c.envVar)
					} else {
						_, _ = fmt.Fprintf(out, "  token from the environment (%s)\n", c.envVar)
					}
				}
				if offline {
					continue
				}
				ctx, cancel := context.WithTimeout(commandContext(cmd), authCheckTimeout)
				tok, err := "", error(nil)
				switch {
				case c.envVar != "":
					tok = pack.TokenFromEnv(c.host)
				case c.session.CredentialHelper != "":
					tok, err = pack.RunCredentialHelper(ctx, c.session.CredentialHelper, c.host)
				default:
					tok = c.session.Token
				}
				var id *pack.Identity
				if err == nil {
					id, err = client.WhoAmI(ctx, c.host, tok)
				}
				cancel()
				var status *pack.StatusError
				switch {
				case errors.Is(err, pack.ErrNoWhoAmI):
					_, _ = fmt.Fprintln(out, "  can't be checked (registry has no whoami endpoint)")
				case errors.As(err, &status) && status.Status == http.StatusUnauthorized:
					rejected++
					_, _ = fmt.Fprintf(out, "  ✗ %s rejected by %s (%s)\n", checked, c.host, status.Detail)
				case err != nil:
					unchecked++
					_, _ = fmt.Fprintf(out, "  ? %s could not be checked: %v\n", checked, err)
				default:
					_, _ = fmt.Fprintf(out, "  ✓ %s is valid, as %s\n", checked, id.Name)
					if id.Expires != nil {
						_, _ = fmt.Fprintf(out, "  %s\n", expiryText(*id.Expires, time.Now()))
					}
				}
			}
			switch {
			case rejected > 0 && unchecked > 0:
				return &exitCodeError{code: exitAuthRejected, err: fmt.Errorf("%d of %d registry credential(s) rejected, and %d could not be checked", rejected, len(creds), unchecked)}
			case rejected > 0:
				return &exitCodeError{code: exitAuthRejected, err: fmt.Errorf("%d of %d registry credential(s) rejected", rejected, len(creds))}
			case unchecked > 0:
				return &exitCodeError{code: exitAuthUnchecked, err: fmt.Errorf("%d of %d registry credential(s) could not be checked (none was rejected)", unchecked, len(creds))}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&offline, "offline", false, "Only list the credentials; don't contact the registries")
	return cmd
}

// registryHostArg normalises and validates a host given on the command line
// (lower-case, no trailing dot, no leading zeros on the port), so login,
// logout and lookups agree on the session key.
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
