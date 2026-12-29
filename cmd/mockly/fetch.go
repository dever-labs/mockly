package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

// offlineFlagHelp is the help of --offline, on every command that resolves
// packs.
const offlineFlagHelp = "Never use the network: take every declared pack from mockly.lock and the local cache, and fail, naming the pack, if one is not pinned or not cached. mockly.lock is not written. With --frozen-lockfile: a run that is guaranteed not to touch the network"

// offlineOptions returns opts made offline when offline is set.
func offlineOptions(opts pack.InstallOptions, offline bool) pack.InstallOptions {
	if offline {
		opts.Offline, opts.OfflineAdvice = true, pack.OfflineFlagAdvice
	}
	return opts
}

func fetchCmd() *cobra.Command {
	var save, offline bool
	cmd := &cobra.Command{
		Use:   "fetch [<ref> ...]",
		Short: "Download packs into the local cache and record them in mockly.lock (optional pre-warm)",
		Long: `Resolve, verify and cache mock packs without starting any servers.

With no arguments, fetches every pack declared in mockly.yaml's packs: list,
using the same resolve + conflict pre-check + verify logic "mockly start" runs.
Packs already pinned in mockly.lock are not re-resolved. Lock entries of
packs that packs: no longer declares are dropped, so mockly.lock pins exactly
what is declared. Useful as a separate build step with network access ahead
of a network-less runtime.

With explicit refs, fetches just those packs into the cache without touching
mockly.yaml or mockly.lock ("try before you commit to it"); a ref for a pack
that mockly.yaml already declares leaves the project pinned to what it
declares. Pass --save to also add the refs to mockly.yaml's packs: list
(replacing the entry for the same pack) and pin them in mockly.lock; they are
then checked for port/path conflicts against the local config and the other
declared packs first.

With --offline nothing is downloaded: every pack must already be pinned in
mockly.lock and present in the cache, and mockly.lock is not written. It is
a check that a later "mockly start --offline" will find everything.

"mockly start" fetches whatever is missing on its own, so this is never a
required step.

Examples:
  mockly fetch
  mockly fetch payments-team/payments-api:^2.3.0
  mockly fetch acme.internal/payments-team/payments-api:2.3.0 --save
  mockly fetch --offline`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if save && len(args) == 0 {
				return usageErrorf(cmd, "--save needs at least one <ref>")
			}
			if save && offline {
				return usageErrorf(cmd, "--save and --offline can't be combined: --save resolves and pins the refs")
			}
			proj, err := loadPackProject(cfgFile)
			if err != nil {
				return err
			}
			defer proj.Close() //nolint:errcheck // nothing is served from it

			if len(args) == 0 && len(proj.specs) == 0 {
				fmt.Printf("No packs declared in %s.\n", proj.configPath)
				if offline {
					return nil // nothing to check, and the lock is not written
				}
				return proj.pruneUndeclared()
			}
			if err := proj.loadLock(); err != nil {
				return err
			}

			if len(args) == 0 {
				installed, err := proj.install(cmd.Context(), proj.specs, offlineOptions(pack.InstallOptions{Local: localFootprint(proj.cfg), Prune: true}, offline))
				if err != nil {
					return err
				}
				printInstalled(installed)
				return nil
			}

			adhoc, err := specsFromArgs(args)
			if err != nil {
				return asUsageError(cmd, err)
			}
			if save {
				return proj.fetchAndSave(cmd.Context(), args, adhoc)
			}

			// Ad-hoc packs aren't merged into this config, so there is
			// nothing to conflict-check them against, and they are only
			// cached: mockly.lock pins what mockly.yaml declares, and "try
			// before you commit to it" must neither re-pin a declared pack
			// (its entry belongs to the ref in mockly.yaml) nor record an
			// undeclared one (nothing would ever read the entry).
			opts := offlineOptions(pack.InstallOptions{SkipConflictCheck: true, NoLockUpdate: map[string]bool{}}, offline)
			for _, s := range adhoc {
				opts.NoLockUpdate[s.Ref.RepositoryRef()] = true
			}
			installed, _, err := proj.resolve(cmd.Context(), adhoc, opts)
			if err != nil {
				return err
			}
			printInstalled(installed)
			for _, in := range installed {
				if proj.declares(in.Entry.Ref) {
					fmt.Printf("  %s is declared in %s: cached only, %s is unchanged (pass --save to switch to this ref)\n",
						in.Entry.Ref, proj.configPath, pack.LockFileName)
				} else {
					fmt.Printf("  %s is not declared in %s: cached only, not pinned in %s (pass --save to add it)\n",
						in.Entry.Ref, proj.configPath, pack.LockFileName)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&save, "save", false, "Also add the fetched refs to mockly.yaml's packs: list")
	cmd.Flags().BoolVar(&offline, "offline", false, offlineFlagHelp)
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
"mockly start" and "mockly fetch" always reuse what mockly.lock pins. Lock
entries of packs that packs: no longer declares are dropped.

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
			defer proj.Close() //nolint:errcheck // nothing is served from it
			if len(proj.specs) == 0 {
				fmt.Printf("No packs declared in %s.\n", proj.configPath)
				return nil
			}
			if err := proj.loadLock(); err != nil {
				return err
			}

			only := map[string]bool{}
			for _, arg := range args {
				ref, err := pack.ParseReference(arg)
				if err != nil {
					return asUsageError(cmd, err)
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
				Local:  localFootprint(proj.cfg),
				Prune:  true,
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
		Long: `Remove the local pack cache: every downloaded pack (its verified tarball
and the files extracted from it), every tarball built by "mockly pack" into
the local build store, and the cache's lock files.

Packs are downloaded again, and verified against mockly.lock, the next time
they are needed. Don't run it while another mockly is fetching packs.

The private copies a running "mockly start --frozen-lockfile" loaded its
packs from (the cache's snapshots directory) are left alone; they are removed
when that mockly exits.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// The lock files go last: they guard the entries removed before.
			for _, root := range []func() (string, error){pack.PacksRoot, pack.BuildsRoot, pack.LocksRoot} {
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

// packProject is the pack-related state of one mockly.yaml: its config, its
// declared packs, and its mockly.lock.
type packProject struct {
	cfg        *config.Config
	configPath string // the main mockly.yaml (directory mode resolved)
	lockPath   string
	specs      []pack.Spec
	lock       *pack.LockFile // as on disk (see loadLock); nil if there is none yet
	// merged is what the last mergePacks did to cfg (nil before it): the
	// per-pack summary `mockly start` prints.
	merged *pack.MergeResult
	// installer is the one Installer of the project, made by the first
	// resolve. A --frozen-lockfile install loads packs from private
	// snapshots that live as long as it does (see pack.ModeFrozen), so it
	// must be kept, by pointer, for as long as cfg is in use — the files
	// cfg names inside the packs (body files, TLS cert/key) are read from
	// there — and then closed, with Close.
	installer *pack.Installer
}

// Close gives up what the project's packs are loaded from: the private
// snapshots of a frozen install, which are removed. After it, the pack
// files cfg names may be gone. Safe to call more than once, and on a nil
// project.
func (p *packProject) Close() error {
	if p == nil || p.installer == nil {
		return nil
	}
	return p.installer.Close()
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
	return &packProject{
		cfg:        cfg,
		configPath: mainPath,
		lockPath:   filepath.Join(filepath.Dir(mainPath), pack.LockFileName),
		specs:      specs,
	}, nil
}

// loadLock reads the project's mockly.lock. It is deliberately not part of
// loadPackProject: a project that declares no packs must never read the
// file, so a stray or unreadable mockly.lock can't break `mockly start`.
func (p *packProject) loadLock() error {
	lock, err := pack.LoadLock(p.lockPath)
	if errors.Is(err, pack.ErrLockEmpty) && len(p.specs) == 0 {
		// An empty mockly.lock next to a config that declares no packs pins
		// nothing and has nothing to pin: there is no lock.
		lock, err = nil, nil
	}
	if err != nil {
		return err
	}
	p.lock = lock
	return nil
}

// pruneUndeclared empties the lock of a project that declares no packs (any
// more): `mockly fetch` with nothing declared. A missing, empty or unreadable
// mockly.lock is left alone — with nothing declared, there is nothing it
// could break.
func (p *packProject) pruneUndeclared() error {
	lock, err := pack.LoadLock(p.lockPath)
	if err != nil || lock == nil || len(lock.Packs) == 0 {
		return nil //nolint:nilerr // see above
	}
	for _, e := range lock.Packs {
		fmt.Fprintf(os.Stderr, "note: %s: dropped %s (%s), which %s does not declare\n", pack.LockFileName, e.Ref, e.ResolvedTag, p.configPath)
	}
	lock.Packs = nil
	return lock.Save(p.lockPath)
}

func (p *packProject) declares(repoRef string) bool {
	for _, s := range p.specs {
		if s.Ref.RepositoryRef() == repoRef {
			return true
		}
	}
	return false
}

// fetchAndSave implements `mockly fetch <ref>... --save`: the refs become
// part of the project, so they are conflict-checked as such — against the
// local config and every pack already declared — before mockly.yaml or
// mockly.lock is touched.
func (p *packProject) fetchAndSave(ctx context.Context, args []string, adhoc []pack.Spec) error {
	// Edit mockly.yaml in memory first: if it can't be edited, fail before
	// fetching or writing anything.
	newConfig, err := addPackRefs(p.configPath, args)
	if err != nil {
		return err
	}

	// The packs: list as it will be: a saved ref replaces the declared entry
	// for the same pack (keeping its remaps), new ones go on the end.
	specs := append([]pack.Spec(nil), p.specs...)
	saved := map[string]bool{}
	for _, a := range adhoc {
		key := a.Ref.RepositoryRef()
		saved[key] = true
		replaced := false
		for i := range specs {
			if specs[i].Ref.RepositoryRef() == key {
				specs[i].Ref, replaced = a.Ref, true
			}
		}
		if !replaced {
			specs = append(specs, a)
		}
	}
	installed, lock, err := p.resolve(ctx, specs, pack.InstallOptions{Local: localFootprint(p.cfg), Prune: true})
	if err != nil {
		return err
	}
	if err := p.mergePacks(installed); err != nil {
		return err
	}

	// mockly.yaml before mockly.lock: if the second write fails, a declared
	// pack whose lock entry is stale or missing is simply resolved on the
	// next run, whereas a lock entry ahead of mockly.yaml would look like an
	// edited tag and be re-resolved away.
	if err := pack.WriteFileAtomic(p.configPath, newConfig); err != nil {
		return fmt.Errorf("writing %s: %w", p.configPath, err)
	}
	if err := lock.Save(p.lockPath); err != nil {
		return err
	}
	p.lock = lock

	var fetched []pack.Installed
	for _, in := range installed {
		if saved[in.Entry.Ref] {
			fetched = append(fetched, in)
		}
	}
	printInstalled(fetched)
	fmt.Printf("Added %d pack(s) to %s\n", len(args), p.configPath)
	return nil
}

// resolve runs the project's installer against the project's lock without
// persisting the result. The installer works on a copy, so p.lock stays
// what is on disk.
func (p *packProject) resolve(ctx context.Context, specs []pack.Spec, opts pack.InstallOptions) ([]pack.Installed, *pack.LockFile, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if p.installer == nil {
		p.installer = &pack.Installer{Client: pack.NewClient(), Log: func(msg string) { fmt.Fprintln(os.Stderr, "note:", msg) }}
	}
	return p.installer.Install(ctx, specs, p.lock.Clone(), opts)
}

// mergePacks loads the installed packs (sandboxed) and merges them into
// p.cfg under the local-wins / later-pack-wins rules, printing the merge's
// warnings to stderr. It is also the second half of the conflict check: the
// installer's pre-check only sees ports, and it takes the loaded mocks and
// their ids to tell two sources fighting over a path from an override.
func (p *packProject) mergePacks(installed []pack.Installed) error {
	packCfgs, warnings, err := pack.LoadInstalled(installed)
	if err != nil {
		return err
	}
	merged, err := pack.MergePacks(p.cfg, packCfgs)
	if err != nil {
		return err
	}
	for _, w := range append(warnings, merged.Warnings...) {
		fmt.Fprintln(os.Stderr, "warn:", w)
	}
	p.merged = merged
	return nil
}

// install runs the installer, merges the packs into p.cfg (unless
// opts.SkipConflictCheck says they aren't part of this config) and persists
// the updated lock — in that order, so a conflict leaves the lock alone.
// Frozen and offline runs never write it: they only ever verify what's
// pinned. Nor does a run that changed nothing: an up-to-date mockly.lock is
// left untouched (mtime, comments and all), so `mockly start` works from a
// read-only directory. A lock that did change and can't be written is an
// error.
func (p *packProject) install(ctx context.Context, specs []pack.Spec, opts pack.InstallOptions) ([]pack.Installed, error) {
	installed, lock, err := p.resolve(ctx, specs, opts)
	if err != nil {
		return nil, err
	}
	if !opts.SkipConflictCheck {
		if err := p.mergePacks(installed); err != nil {
			return nil, err
		}
	}
	if opts.Mode != pack.ModeFrozen && !opts.Offline && !lock.Equal(p.lock) {
		if err := lock.Save(p.lockPath); err != nil {
			return nil, err
		}
	}
	p.lock = lock
	return installed, nil
}

// loadEffectiveProject loads the config at path and merges in every pack its
// packs: list declares — installing whatever is missing (per opts), loading
// each pack sandboxed, and applying the local-wins / later-pack-wins merge
// (see packProject.install). Warnings go to stderr. A config without packs:
// is returned as loaded, without mockly.lock ever being read. proj.cfg is
// the effective config and proj.merged the per-pack summary (nil when the
// config declares no packs).
//
// The --ui-port/--api-port overrides are applied here, before anything else
// looks at the config, so the conflict pre-check sees the ports Mockly will
// really bind.
//
// The caller owns the project and must Close it once nothing reads the
// files proj.cfg names any more (see packProject.installer). On an error
// there is nothing to close.
func loadEffectiveProject(ctx context.Context, path string, opts pack.InstallOptions) (*packProject, error) {
	proj, err := loadPackProject(path)
	if err != nil {
		return nil, err
	}
	if uiPort > 0 {
		proj.cfg.Mockly.UI.Port = uiPort
	}
	if apiPort > 0 {
		proj.cfg.Mockly.API.Port = apiPort
	}
	if len(proj.specs) == 0 {
		return proj, nil
	}
	if err := proj.loadLock(); err != nil {
		return nil, err
	}
	opts.Local = localFootprint(proj.cfg)
	if _, err := proj.install(ctx, proj.specs, opts); err != nil {
		proj.Close() //nolint:errcheck,gosec // already failing; what a failed install left is removed
		return nil, err
	}
	return proj, nil
}

// printPackSummary prints what each merged pack contributed, one line per
// pack in the style of the start banner: its ref and resolved version, its
// served mocks by protocol, and its remaps. Nothing for a config without
// packs (merged == nil).
func printPackSummary(w io.Writer, merged *pack.MergeResult) {
	if merged == nil {
		return
	}
	for _, p := range merged.Packs {
		_, _ = fmt.Fprintf(w, "→ Pack              %s\n", p)
	}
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
