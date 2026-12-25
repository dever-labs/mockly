package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

// reloadConfig loads and validates the config at path, exactly like the
// start command's initial load, so --watch reloads use the same rules
// (inline schema refs resolved, defaults applied, validated) as startup.
// It never applies a reload that fails: the caller keeps serving the
// previously loaded config.
//
// Packs are re-merged from the lock and the local cache only (offline): a
// running instance never resolves or fetches packs, and never writes the
// lock. A pack added to packs: while running is reported as needing a
// restart. When the instance was started with --frozen-lockfile (frozen),
// every reload is held to the same standard as the start was: the lock must
// still cover packs: exactly, and each cached pack is re-verified against
// the digests it pins.
func reloadConfig(path string, frozen bool) (*config.Config, error) {
	opts := pack.InstallOptions{Offline: true}
	if frozen {
		opts.Mode = pack.ModeFrozen
	}
	cfg, err := loadEffectiveConfig(context.Background(), path, opts)
	if err != nil {
		return nil, err
	}
	if errs := config.Validate(cfg); len(errs) > 0 {
		msg := fmt.Sprintf("%d validation error(s)", len(errs))
		for _, e := range errs {
			msg += "\n  - " + e.Error()
		}
		return nil, fmt.Errorf("%s", msg)
	}
	return cfg, nil
}

// listening lists what a config makes Mockly listen on: every enabled
// protocol's port, and each HTTP listener by name. A reload can only swap
// mocks on servers that are already running, so a config that listens on
// anything else cannot be applied without a restart.
func listening(cfg *config.Config) []string {
	var out []string
	for protocol, endpoints := range pack.ComputeFootprint(cfg) {
		if protocol == "http" {
			continue
		}
		for _, ep := range endpoints {
			out = append(out, fmt.Sprintf("%s on :%d", protocol, ep.Port))
		}
	}
	if h := cfg.Protocols.HTTP; h != nil && h.Enabled {
		out = append(out, fmt.Sprintf("http on :%d", h.Port))
		for _, l := range h.Listeners {
			out = append(out, fmt.Sprintf("http listener %q on :%d", l.Name, l.Port))
		}
	}
	sort.Strings(out)
	return out
}

// restartNeeded reports why reloaded can't be applied to an instance that
// is serving running — "" if it can.
func restartNeeded(running, reloaded *config.Config) string {
	was, now := listening(running), listening(reloaded)
	if strings.Join(was, "\n") == strings.Join(now, "\n") {
		return ""
	}
	diff := func(a, b []string) []string {
		in := map[string]bool{}
		for _, s := range b {
			in[s] = true
		}
		var out []string
		for _, s := range a {
			if !in[s] {
				out = append(out, s)
			}
		}
		return out
	}
	var parts []string
	if gone := diff(was, now); len(gone) > 0 {
		parts = append(parts, "no longer used: "+strings.Join(gone, ", "))
	}
	if added := diff(now, was); len(added) > 0 {
		parts = append(parts, "new: "+strings.Join(added, ", "))
	}
	return strings.Join(parts, "; ")
}

// watchedFiles returns the files the effective config at cfgPath is loaded
// from, as absolute paths: the main config, everything it includes, and —
// when it declares packs — the mockly.lock next to it.
func watchedFiles(cfgPath string) (map[string]bool, error) {
	files, err := config.ResolvedFiles(cfgPath)
	if err != nil {
		return nil, err
	}
	// Only a config with packs: reads the lock. If the config can't be
	// loaded right now, watch the lock anyway.
	if cfg, err := config.Load(cfgPath); err != nil || len(cfg.Packs) > 0 {
		files = append(files, filepath.Join(filepath.Dir(files[0]), pack.LockFileName))
	}
	set := make(map[string]bool, len(files))
	for _, f := range files {
		abs, err := filepath.Abs(f)
		if err != nil {
			abs = f
		}
		set[filepath.Clean(abs)] = true
	}
	return set, nil
}

// isTempFile recognises the scratch files editors and atomic writers leave
// in a directory for a moment (".mockly.lock.tmp-123", "mockly.yaml~",
// ".mockly.yaml.swp", "4913"), which must never trigger a reload.
func isTempFile(name string) bool {
	base := filepath.Base(name)
	return strings.HasPrefix(base, ".") || strings.HasSuffix(base, "~") || strings.Contains(base, ".tmp") ||
		strings.HasSuffix(base, ".swp") || strings.HasSuffix(base, ".swx") || strings.HasSuffix(base, ".bak") || base == "4913"
}

// watchConfig watches every file that contributed to the config at cfgPath
// (main file, directory-mode auto-included siblings, explicit Include globs,
// and mockly.lock when packs are declared) and calls apply with the freshly
// reloaded config each time one of them changes, until ctx is done. running
// is the config the instance was started with; frozen whether it was
// started with --frozen-lockfile (see reloadConfig).
//
// Scope: a reload only updates mocks on already-running protocol servers
// (the same SetMocks/SetRules/SetMailboxes/SetFiles code path the
// management API's bulk-set endpoints use). A reloaded config that would
// listen on a different set of ports — a protocol enabled or disabled, a
// port changed, a pack with its own HTTP listener added or removed — is not
// applied at all: it needs a restart, and saying so beats serving a config
// whose mocks sit on listeners that don't exist. Reload failures (invalid
// YAML, failed validation) are logged to stderr too; in every such case the
// previous config keeps serving.
//
// fsnotify watches directories rather than individual files so edits made
// via an atomic rename (as many editors/tools do) are still seen. Events are
// matched back to the watched files by absolute path — anything else in
// those directories (another program's output, an editor's or a lock's temp
// file) is ignored — and rapid bursts of events (common with editor saves)
// are debounced.
func watchConfig(ctx context.Context, cfgPath string, running *config.Config, frozen bool, apply func(*config.Config)) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("starting config watcher: %w", err)
	}
	defer func() { _ = watcher.Close() }()

	watchedDirs := map[string]bool{}
	addDirsFor := func(files map[string]bool) {
		for f := range files {
			dir := filepath.Dir(f)
			if watchedDirs[dir] {
				continue
			}
			if err := watcher.Add(dir); err != nil {
				fmt.Fprintf(os.Stderr, "warn: watch %q: %v\n", dir, err)
				continue
			}
			watchedDirs[dir] = true
		}
	}

	files, err := watchedFiles(cfgPath)
	if err != nil {
		return fmt.Errorf("resolving files to watch: %w", err)
	}
	addDirsFor(files)
	fmt.Printf("→ Watching config   %s (%d file(s))\n", cfgPath, len(files))

	// refresh re-resolves the watched set: an include glob may match a file
	// that was just created, or stop matching one that was removed.
	refresh := func() {
		if now, err := watchedFiles(cfgPath); err == nil {
			files = now
			addDirsFor(files)
		}
	}

	const debounce = 200 * time.Millisecond
	reloadCh := make(chan struct{}, 1)
	var timer *time.Timer
	reload := func() {
		refresh()
		cfg, err := reloadConfig(cfgPath, frozen)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: config reload failed, keeping previous config: %v\n", err)
			return
		}
		if why := restartNeeded(running, cfg); why != "" {
			fmt.Fprintf(os.Stderr, "error: config reload not applied, keeping previous config: the change needs a restart, because it changes what Mockly listens on (%s)\n", why)
			return
		}
		apply(cfg)
		fmt.Println("→ Config reloaded")
	}

	for {
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return nil
		case <-reloadCh:
			reload()
		case event, ok := <-watcher.Events:
			if !ok {
				return nil
			}
			if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove) == 0 {
				continue
			}
			name := event.Name
			if abs, err := filepath.Abs(name); err == nil {
				name = filepath.Clean(abs)
			}
			if !files[name] {
				// Not one of ours — unless it is a config file that an
				// include glob has just started to match.
				if isTempFile(name) || event.Op&(fsnotify.Create|fsnotify.Rename) == 0 {
					continue
				}
				if ext := filepath.Ext(name); ext != ".yaml" && ext != ".yml" {
					continue
				}
				if refresh(); !files[name] {
					continue
				}
			}
			if timer != nil {
				timer.Stop()
			}
			timer = time.AfterFunc(debounce, func() {
				select {
				case reloadCh <- struct{}{}:
				default: // a reload is already pending
				}
			})
		case err, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			fmt.Fprintf(os.Stderr, "warn: config watcher error: %v\n", err)
		}
	}
}
