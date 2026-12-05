package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

func fetchCmd() *cobra.Command {
	var save bool
	cmd := &cobra.Command{
		Use:   "fetch [<ref> ...]",
		Short: "Download packs into the local cache and record them in mockly.lock (optional pre-warm)",
		Long: `Resolve, verify and cache mock packs without starting any servers.

With no arguments, fetches every pack declared in mockly.yaml's packs: list,
using the same resolve + conflict pre-check + verify logic "mockly start" runs.
Packs already pinned in mockly.lock are not re-resolved. Useful as a separate
build step with network access ahead of a network-less runtime.

With explicit refs, fetches just those packs and records them in mockly.lock
without touching mockly.yaml ("try before you commit to it"). Pass --save to
also add them to mockly.yaml's packs: list.

"mockly start" fetches whatever is missing on its own, so this is never a
required step.

Examples:
  mockly fetch
  mockly fetch payments-team/payments-api:^2.3.0
  mockly fetch acme.internal/payments-team/payments-api:2.3.0 --save`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if save && len(args) == 0 {
				return fmt.Errorf("--save needs at least one <ref>")
			}
			proj, err := loadPackProject(cfgFile)
			if err != nil {
				return err
			}

			specs, opts := proj.specs, pack.InstallOptions{Local: proj.local}
			if len(args) > 0 {
				if specs, err = specsFromArgs(args); err != nil {
					return err
				}
				// Ad-hoc packs aren't merged into this config, so there is
				// nothing to conflict-check them against.
				opts = pack.InstallOptions{SkipConflictCheck: true}
			}
			if len(specs) == 0 {
				fmt.Printf("No packs declared in %s.\n", proj.configPath)
				return nil
			}

			installed, err := proj.install(cmd.Context(), specs, opts)
			if err != nil {
				return err
			}
			printInstalled(installed)

			if save {
				for _, arg := range args {
					if err := savePackRef(proj.configPath, arg); err != nil {
						return err
					}
				}
				fmt.Printf("Added %d pack(s) to %s\n", len(args), proj.configPath)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&save, "save", false, "Also add the fetched refs to mockly.yaml's packs: list")
	return cmd
}

func updateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "update [<ref> ...]",
		Short: "Re-resolve pack versions to the newest matching release and rewrite mockly.lock",
		Long: `Re-resolve the packs declared in mockly.yaml to the newest published version
that still satisfies each tag/range, fetch and verify them, and rewrite their
mockly.lock entries.

This is the only command that moves a locked pack to a newer version —
"mockly start" and "mockly fetch" always reuse what mockly.lock pins.

With refs, only those packs are updated (they must be declared in packs:);
the rest stay pinned.

Examples:
  mockly update
  mockly update payments-team/payments-api`,
		RunE: func(cmd *cobra.Command, args []string) error {
			proj, err := loadPackProject(cfgFile)
			if err != nil {
				return err
			}
			if len(proj.specs) == 0 {
				fmt.Printf("No packs declared in %s.\n", proj.configPath)
				return nil
			}

			only := map[string]bool{}
			for _, arg := range args {
				ref, err := pack.ParseReference(arg)
				if err != nil {
					return err
				}
				key := ref.RepositoryRef()
				if !proj.declares(key) {
					return fmt.Errorf("%s is not declared in the packs: list of %s", key, proj.configPath)
				}
				only[key] = true
			}

			before := map[string]string{}
			for _, s := range proj.specs {
				if e := proj.lock.Find(s.Ref.RepositoryRef()); e != nil {
					before[e.Ref] = e.ResolvedTag
				}
			}
			installed, err := proj.install(cmd.Context(), proj.specs, pack.InstallOptions{
				Mode:   pack.ModeUpdate,
				Update: only,
				Local:  proj.local,
			})
			if err != nil {
				return err
			}
			for _, in := range installed {
				e := in.Entry
				switch old := before[e.Ref]; {
				case old == "":
					fmt.Printf("  %s %s → %s (new)\n", e.Ref, displayTag(e.Tag), e.ResolvedTag)
				case old != e.ResolvedTag:
					fmt.Printf("  %s %s: %s → %s\n", e.Ref, displayTag(e.Tag), old, e.ResolvedTag)
				default:
					fmt.Printf("  %s %s: %s (up to date)\n", e.Ref, displayTag(e.Tag), e.ResolvedTag)
				}
			}
			return nil
		},
	}
}

func cacheCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cache",
		Short: "Manage the local pack cache",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "clean",
		Short: "Remove all downloaded packs and locally built pack tarballs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, root := range []func() (string, error){pack.PacksRoot, pack.BuildsRoot} {
				dir, err := root()
				if err != nil {
					return err
				}
				if err := os.RemoveAll(dir); err != nil {
					return fmt.Errorf("removing %s: %w", dir, err)
				}
				fmt.Printf("Removed %s\n", dir)
			}
			return nil
		},
	})
	return cmd
}

// packProject is the pack-related state of one mockly.yaml: its declared
// packs, its own footprint, and its mockly.lock.
type packProject struct {
	cfg        *config.Config
	configPath string // the main mockly.yaml (directory mode resolved)
	lockPath   string
	specs      []pack.Spec
	local      pack.Footprint
	lock       *pack.LockFile // nil if mockly.lock doesn't exist yet
}

func loadPackProject(cfgPath string) (*packProject, error) {
	mainPath := cfgPath
	if info, err := os.Stat(cfgPath); err == nil && info.IsDir() {
		mainPath = filepath.Join(cfgPath, "mockly.yaml")
	}
	cfg, err := loadResolvedConfig(cfgPath)
	if err != nil {
		return nil, err
	}
	specs, err := pack.ParseSpecs(cfg.Packs)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", mainPath, err)
	}
	lockPath := filepath.Join(filepath.Dir(mainPath), pack.LockFileName)
	lock, err := pack.LoadLock(lockPath)
	if err != nil {
		return nil, err
	}
	return &packProject{
		cfg:        cfg,
		configPath: mainPath,
		lockPath:   lockPath,
		specs:      specs,
		local:      localFootprint(cfg),
		lock:       lock,
	}, nil
}

func (p *packProject) declares(repoRef string) bool {
	for _, s := range p.specs {
		if s.Ref.RepositoryRef() == repoRef {
			return true
		}
	}
	return false
}

// install runs the installer and persists the updated lock. Frozen and
// offline runs never write it: they only ever verify what's pinned.
func (p *packProject) install(ctx context.Context, specs []pack.Spec, opts pack.InstallOptions) ([]pack.Installed, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	in := &pack.Installer{Client: pack.NewClient()}
	installed, lock, err := in.Install(ctx, specs, p.lock, opts)
	if err != nil {
		return nil, err
	}
	if opts.Mode != pack.ModeFrozen && !opts.Offline {
		if err := lock.Save(p.lockPath); err != nil {
			return nil, err
		}
	}
	p.lock = lock
	return installed, nil
}

// loadEffectiveConfig loads the config at path and merges in every pack its
// packs: list declares — installing whatever is missing (per opts), loading
// each pack sandboxed, and applying the local-wins / later-pack-wins merge.
// Warnings go to stderr. A config without packs: is returned as loaded.
func loadEffectiveConfig(ctx context.Context, path string, opts pack.InstallOptions) (*config.Config, error) {
	proj, err := loadPackProject(path)
	if err != nil {
		return nil, err
	}
	if len(proj.specs) == 0 {
		return proj.cfg, nil
	}
	opts.Local = proj.local
	installed, err := proj.install(ctx, proj.specs, opts)
	if err != nil {
		return nil, err
	}
	packCfgs, warnings, err := pack.LoadInstalled(installed)
	if err != nil {
		return nil, err
	}
	mergeWarnings, err := pack.MergePacks(proj.cfg, packCfgs)
	if err != nil {
		return nil, err
	}
	for _, w := range append(warnings, mergeWarnings...) {
		fmt.Fprintln(os.Stderr, "warn:", w)
	}
	return proj.cfg, nil
}

// localFootprint is what the local config itself binds: its protocols plus
// Mockly's own management UI/API ports, which a pack must not take either.
func localFootprint(cfg *config.Config) pack.Footprint {
	fp := pack.ComputeFootprint(cfg)
	if cfg.Mockly.API.Port > 0 {
		fp["mockly management API"] = []pack.Endpoint{{Port: cfg.Mockly.API.Port}}
	}
	if cfg.Mockly.UI.Enabled && cfg.Mockly.UI.Port > 0 {
		fp["mockly UI"] = []pack.Endpoint{{Port: cfg.Mockly.UI.Port}}
	}
	return fp
}

func specsFromArgs(args []string) ([]pack.Spec, error) {
	cfgSpecs := make([]config.PackSpec, len(args))
	for i, a := range args {
		cfgSpecs[i] = config.PackSpec{Ref: a}
	}
	return pack.ParseSpecs(cfgSpecs)
}

func printInstalled(installed []pack.Installed) {
	for _, in := range installed {
		fmt.Printf("  %s %s → %s  %s\n", in.Entry.Ref, displayTag(in.Entry.Tag), in.Entry.ResolvedTag, in.Entry.Integrity)
	}
}

func displayTag(tag string) string {
	if tag == "" {
		return pack.LatestTag
	}
	return tag
}
