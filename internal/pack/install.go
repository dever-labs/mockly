package pack

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// Mode selects how Install treats existing mockly.lock entries.
type Mode int

const (
	// ModeLocked is the default (`mockly start`, `mockly fetch`): a lock entry
	// whose as-written tag still matches mockly.yaml is used as-is and never
	// re-resolved; packs with no entry (or whose tag was edited) are resolved
	// and added. Same lock, same result, every run.
	ModeLocked Mode = iota
	// ModeUpdate (`mockly update`) re-resolves ranges to the newest matching
	// versions and rewrites their lock entries.
	ModeUpdate
	// ModeFrozen (`--frozen-lockfile`) never resolves: the lock must exist and
	// cover every declared pack, and every digest is verified against it.
	ModeFrozen
)

// Installer resolves, pre-checks, downloads, verifies and caches packs.
type Installer struct {
	Client *Client
	// Concurrency bounds parallel registry requests (default 8).
	Concurrency int
}

// InstallOptions tunes one Install call.
type InstallOptions struct {
	Mode Mode
	// Update limits ModeUpdate to these host/namespace/name refs; empty means
	// every spec. Specs not listed behave as in ModeLocked.
	Update map[string]bool
	// Local is the local config's footprint, which pack footprints are checked
	// against. Ignored when SkipConflictCheck is set.
	Local Footprint
	// SkipConflictCheck skips the footprint pre-check — for ad-hoc
	// `mockly fetch <ref>`, whose pack isn't merged into any config.
	SkipConflictCheck bool
	// Offline fails instead of touching the network: every pack must already
	// be pinned in the lock and present in the cache. Used when a running
	// `mockly start --watch` reloads its config — a running instance never
	// fetches packs.
	Offline bool
}

// Installed is one pack ready to use: its lock entry and cached contents.
type Installed struct {
	Spec  Spec
	Entry LockEntry
	Pack  *CachedPack
}

// resolved is a pack after stage 1 (manifest known, tarball not yet fetched).
type resolved struct {
	spec      Spec
	entry     LockEntry
	footprint Footprint
	cached    *CachedPack // non-nil if the tarball is already in the cache
}

// Install brings every spec into the cache and returns them, in spec order,
// with lock updated in place (lock may be nil: a new one is created and
// returned). It runs in two stages so nothing large is downloaded before the
// conflict pre-check passes:
//
//  1. per pack, concurrently: reuse the lock entry (ModeLocked/Frozen) or
//     resolve the tag via index.json; then take the footprint from the cached
//     pack if present, else fetch the tiny manifest.json and verify it
//     against manifest_integrity when the lock pins one;
//  2. footprint conflict pre-check across local config + all packs, in
//     declaration order;
//  3. per uncached pack, concurrently: fetch pack.tar.gz, verify its digest
//     against the lock / manifest, validate and extract it into the cache.
func (in *Installer) Install(ctx context.Context, specs []Spec, lock *LockFile, opts InstallOptions) ([]Installed, *LockFile, error) {
	if lock == nil {
		if opts.Mode == ModeFrozen {
			return nil, nil, (*LockFile)(nil).CheckDrift(nil)
		}
		lock = &LockFile{Version: LockVersion}
	}
	if opts.Mode == ModeFrozen {
		refs := make([]Reference, len(specs))
		for i, s := range specs {
			refs[i] = s.Ref
		}
		if err := lock.CheckDrift(refs); err != nil {
			return nil, nil, err
		}
	}

	res := make([]*resolved, len(specs))
	err := in.parallel(ctx, len(specs), func(ctx context.Context, i int) error {
		r, err := in.resolve(ctx, specs[i], lock.Find(specs[i].Ref.RepositoryRef()), opts)
		res[i] = r
		return err
	})
	if err != nil {
		return nil, nil, err
	}

	if !opts.SkipConflictCheck {
		fps := make([]PackFootprint, len(res))
		for i, r := range res {
			fps[i] = PackFootprint{
				Ref:        r.spec.Ref.RepositoryRef() + ":" + r.entry.ResolvedTag,
				Footprint:  r.footprint,
				PortOffset: r.spec.PortOffset,
				PathPrefix: r.spec.PathPrefix,
			}
		}
		if err := CheckConflicts(opts.Local, fps); err != nil {
			return nil, nil, err
		}
	}

	out := make([]Installed, len(res))
	err = in.parallel(ctx, len(res), func(ctx context.Context, i int) error {
		r := res[i]
		p := r.cached
		if p == nil {
			tarball, err := in.Client.FetchTarball(ctx, r.spec.Ref, r.entry.ResolvedTag)
			if err != nil {
				return err
			}
			if p, err = StoreCached(r.entry.Integrity, tarball); err != nil {
				return fmt.Errorf("pack: %s:%s: %w", r.spec.Ref.RepositoryRef(), r.entry.ResolvedTag, err)
			}
		}
		out[i] = Installed{Spec: r.spec, Entry: r.entry, Pack: p}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	for _, o := range out {
		lock.Upsert(o.Entry)
	}
	return out, lock, nil
}

// resolve runs stage 1 for one spec.
func (in *Installer) resolve(ctx context.Context, spec Spec, locked *LockEntry, opts InstallOptions) (*resolved, error) {
	ref := spec.Ref
	reresolve := opts.Mode == ModeUpdate && (len(opts.Update) == 0 || opts.Update[ref.RepositoryRef()])
	useLock := locked != nil && locked.Tag == ref.Tag && !reresolve

	if useLock {
		// Fully offline when the pinned tarball is already cached.
		cached, err := LoadCached(locked.Integrity)
		if err != nil {
			return nil, err
		}
		if cached != nil {
			return &resolved{spec: spec, entry: *locked, footprint: cached.Manifest.Footprint, cached: cached}, nil
		}
		if opts.Offline {
			return nil, fmt.Errorf("pack: %s:%s is not in the local cache (restart mockly to fetch it)", ref.RepositoryRef(), locked.ResolvedTag)
		}
		m, raw, err := in.Client.FetchManifest(ctx, ref, locked.ResolvedTag)
		if err != nil {
			return nil, err
		}
		if err := VerifyIntegrity(raw, locked.ManifestIntegrity); err != nil {
			return nil, fmt.Errorf("pack: %s:%s manifest.json does not match %s: %w", ref.RepositoryRef(), locked.ResolvedTag, LockFileName, err)
		}
		if FormatIntegrity(m.Tarball.SHA256) != locked.Integrity {
			return nil, fmt.Errorf("pack: %s:%s manifest names a different tarball than %s pins", ref.RepositoryRef(), locked.ResolvedTag, LockFileName)
		}
		return &resolved{spec: spec, entry: *locked, footprint: m.Footprint}, nil
	}

	// Unreachable for ModeFrozen: CheckDrift guaranteed a matching entry.
	if opts.Offline {
		return nil, fmt.Errorf("pack: %s is not pinned in %s (restart mockly to resolve it)", ref, LockFileName)
	}
	tag := ref.Tag
	if !ref.IsExact() {
		ix, err := in.Client.FetchIndex(ctx, ref)
		if err != nil {
			return nil, err
		}
		if tag, err = ResolveTag(ref, ix.Tags()); err != nil {
			return nil, fmt.Errorf("pack: %s: %w", ref, err)
		}
	}
	m, raw, err := in.Client.FetchManifest(ctx, ref, tag)
	if err != nil {
		return nil, err
	}
	entry := LockEntry{
		Ref:               ref.RepositoryRef(),
		Tag:               ref.Tag,
		ResolvedTag:       tag,
		Integrity:         FormatIntegrity(m.Tarball.SHA256),
		ManifestIntegrity: DigestBytes(raw),
	}
	cached, err := LoadCached(entry.Integrity)
	if err != nil {
		return nil, err
	}
	return &resolved{spec: spec, entry: entry, footprint: m.Footprint, cached: cached}, nil
}

// parallel runs fn for 0..n-1 with bounded concurrency, returning the first
// error (and cancelling the rest).
func (in *Installer) parallel(ctx context.Context, n int, fn func(context.Context, int) error) error {
	limit := in.Concurrency
	if limit <= 0 {
		limit = 8
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := fn(ctx, i); err != nil {
				mu.Lock()
				if first == nil || (errors.Is(first, context.Canceled) && !errors.Is(err, context.Canceled)) {
					first = err
				}
				mu.Unlock()
				cancel()
			}
		}(i)
	}
	wg.Wait()
	return first
}
