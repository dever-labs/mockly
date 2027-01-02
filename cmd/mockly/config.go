package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

func configCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Work with Mockly config files",
	}
	cmd.AddCommand(configValidateCmd())
	return cmd
}

// requireExplicitConfig fails if the user named a config with -c/--config and
// nothing is there. The loader reads a missing file as an empty config —
// that is how mockly runs without a mockly.yaml at all — which is right for
// the default path and wrong for one somebody typed: "-c typo.yaml" would
// start with the defaults, serving none of the mocks (and checking none of
// the packs) the file was supposed to bring.
func requireExplicitConfig(cmd *cobra.Command) error {
	flag := cmd.Flags().Lookup("config")
	if flag == nil || !flag.Changed {
		return nil
	}
	if _, err := os.Stat(cfgFile); err != nil {
		return fmt.Errorf("config %q: %w", cfgFile, err)
	}
	return nil
}

func configValidateCmd() *cobra.Command {
	var frozenLockfile, strict bool
	cmd := &cobra.Command{
		Use:   "validate [file]",
		Short: "Validate a config file without starting any servers",
		Long: `Parses and structurally validates a Mockly config file with no side
effects (no ports bound, no servers started). Reports YAML parse errors,
duplicate mock IDs within a protocol, and invalid regular expressions
(path_regex/uri_regex fields and any "re:..." matcher value).

Any inline schema reference (openapi:/asyncapi:/proto:) is also resolved,
so a broken or stale spec is caught here too, same as it would be at
"mockly start".

Mock packs declared under packs: are part of the config: they are merged in
exactly as "mockly start" merges them (same sandboxed load, same conflict
checks, same id rules), and the merged result is what gets validated. This
never touches the network and never writes mockly.lock — packs are taken
from mockly.lock and the local cache only. If a declared pack is not pinned
or not cached, the config cannot be validated and the command fails saying
so: run "mockly fetch" first.

With --frozen-lockfile the packs are held to what "mockly start
--frozen-lockfile" holds them to: mockly.lock must exist and match packs:
exactly, and every cached pack is verified against the digests the lock pins
(the cached tarball must have the pinned digest and the extracted files must
be exactly its content), so a config that validates this way is one a frozen
start accepts from the same lock and cache. It is still offline: where a
frozen start downloads a pack that is missing from the cache, validation
fails and says to run "mockly fetch".

A key Mockly does not read (a misspelling, or a setting at the wrong level)
is printed as a warning, with its file and line, as "mockly start" does; with
--strict such keys in your own config files fail the validation too.

Exits non-zero if the file is missing or invalid, so this can be wired into
a CI step or pre-commit hook.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := cfgFile
			if len(args) == 1 {
				path = args[0]
			}
			if _, err := os.Stat(path); err != nil {
				return fmt.Errorf("config %q: %w", path, err)
			}
			opts := pack.InstallOptions{Offline: true}
			if frozenLockfile {
				opts.Mode = pack.ModeFrozen
			}
			proj, err := loadEffectiveProject(cmd.Context(), path, opts)
			var missing *pack.NotAvailableOfflineError
			if errors.As(err, &missing) {
				return fmt.Errorf("config %q: cannot validate: pack %s %s, and validation never uses the network — run `mockly fetch` first",
					path, missing.Ref, missing.Reason)
			}
			if err != nil {
				return fmt.Errorf("config %q: %w", path, err)
			}
			defer proj.Close() //nolint:errcheck // nothing is served from it
			cfg := proj.cfg
			warnDeprecatedUIPort(os.Stderr, cfg)
			errs := config.Validate(cfg)
			if len(errs) > 0 {
				for _, e := range errs {
					fmt.Fprintln(os.Stderr, "error:", e)
				}
				return fmt.Errorf("%s: %d validation error(s) found", path, len(errs))
			}
			printConfigWarnings(cfg)
			// Already printed as warnings by the load.
			if n := len(cfg.UnknownKeys()); strict && n > 0 {
				return fmt.Errorf("%s: %d unknown key(s) found (--strict)", path, n)
			}
			fmt.Printf("%s: valid\n", path)
			if proj.merged != nil {
				for _, p := range proj.merged.Packs {
					fmt.Printf("  with pack %s\n", p)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&frozenLockfile, "frozen-lockfile", false, "Validate the packs as \"mockly start --frozen-lockfile\" would use them: fail if mockly.lock is missing, empty or out of sync with packs:, and verify every cached pack against the digests pinned in mockly.lock. Still never downloads anything")
	cmd.Flags().BoolVar(&strict, "strict", false, "Fail when the config files have keys Mockly does not read (by default they are warnings)")
	return cmd
}
