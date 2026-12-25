package pack

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	// ModeFrozen (`--frozen-lockfile`) never resolves and never changes the
	// lock: the lock must exist and cover every declared pack. Nothing is
	// taken on trust: a pack that has to be downloaded is verified against
	// the pinned digests as always, and one already in the cache has its
	// files re-hashed (see CachedPack.Verify) instead of being trusted as-is.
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
	// `mockly fetch <ref>`, whose pack isn't merged into any config. The
	// pre-check covers ports only; MergePacks checks paths, on loaded packs.
	SkipConflictCheck bool
	// Offline fails instead of touching the network: every pack must already
	// be pinned in the lock and present in the cache. Used when a running
	// `mockly start --watch` reloads its config — a running instance never
	// resolves or fetches packs.
	Offline bool
	// NoLockUpdate lists host/namespace/name refs whose lock entries Install
	// must leave exactly as they are, even though it resolves, fetches and
	// caches those packs — for an ad-hoc `mockly fetch <ref>` of a pack that
	// mockly.yaml declares, which must not re-pin the project.
	NoLockUpdate map[string]bool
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
	served    *Manifest   // the registry's manifest.json; nil when lock + cache made fetching it unnecessary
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
//  2. footprint conflict pre-check (ports) across local config + all packs,
//     in declaration order;
//  3. per uncached pack, concurrently: fetch pack.tar.gz, verify its digest
//     against the lock / manifest, validate it, require the manifest bundled
//     inside to be the one the registry served (so the footprint that was
//     pre-checked is the footprint that gets installed), and extract it into
//     the cache.
func (in *Installer) Install(ctx context.Context, specs []Spec, lock *LockFile, opts InstallOptions) ([]Installed, *LockFile, error) {
	// Before any request can carry a token: no env-var token may be
	// ambiguous between two of the hosts this project talks to.
	if !opts.Offline {
		hosts := []string{defaultHost()}
		for _, s := range specs {
			hosts = append(hosts, s.Ref.Host)
		}
		if err := TokenEnvConflict(hosts); err != nil {
			return nil, nil, err
		}
	}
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
			p, err = storeCached(r.entry.Integrity, tarball, func(a *Archive) error {
				return checkBundledManifest(r.served, a.Manifest)
			})
			if err != nil {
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
		if !opts.NoLockUpdate[o.Entry.Ref] {
			lock.Upsert(o.Entry)
		}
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
			// The cache is keyed by digest alone; make sure what the lock
			// pins under this pack's name really is this pack.
			if cached.Manifest.Name != ref.Repository() || cached.Manifest.Tag != locked.ResolvedTag {
				return nil, fmt.Errorf("pack: %s pins %s:%s to %s, but that tarball is %s:%s",
					LockFileName, ref.RepositoryRef(), locked.ResolvedTag, locked.Integrity, cached.Manifest.Name, cached.Manifest.Tag)
			}
			if opts.Mode == ModeFrozen {
				if err := cached.Verify(); err != nil {
					return nil, fmt.Errorf("pack: %s:%s: the cached copy in %s no longer matches what was downloaded (%w); run `mockly cache clean` to fetch it again",
						ref.RepositoryRef(), locked.ResolvedTag, cached.Dir, err)
				}
			}
			return &resolved{spec: spec, entry: *locked, footprint: cached.Manifest.Footprint, cached: cached}, nil
		}
		if opts.Offline {
			return nil, fmt.Errorf("pack: %s:%s is not in the local cache: %s", ref.RepositoryRef(), locked.ResolvedTag, offlineAdvice)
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
		return &resolved{spec: spec, entry: *locked, footprint: m.Footprint, served: m}, nil
	}

	// Unreachable for ModeFrozen: CheckDrift guaranteed a matching entry.
	if opts.Offline {
		return nil, fmt.Errorf("pack: %s is not pinned in %s: %s", ref, LockFileName, offlineAdvice)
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
	// Published versions are immutable. Resolving to the version the lock
	// already pins must therefore find the content it pins — whatever the
	// mode, and whether we got here through `mockly update` or an edited tag.
	if locked != nil && locked.ResolvedTag == tag {
		if err := checkUnchanged(ref, locked, entry); err != nil {
			return nil, err
		}
	}
	cached, err := LoadCached(entry.Integrity)
	if err != nil {
		return nil, err
	}
	if cached != nil {
		if err := checkBundledManifest(m, cached.Manifest); err != nil {
			return nil, fmt.Errorf("pack: %s:%s: %w", ref.RepositoryRef(), tag, err)
		}
	}
	return &resolved{spec: spec, entry: entry, footprint: m.Footprint, served: m, cached: cached}, nil
}

// offlineAdvice ends the errors for a pack an offline Install can't provide —
// one added to packs: (or re-tagged) while `mockly start --watch` is running.
const offlineAdvice = "a running mockly never resolves or fetches packs, so restart it " +
	"(or run `mockly fetch` and save the config again)"

// checkUnchanged fails if the registry now serves different content for a
// version than mockly.lock recorded for it — the go.sum rule: a pinned
// version never silently changes underneath you.
func checkUnchanged(ref Reference, locked *LockEntry, now LockEntry) error {
	const advice = "published versions are immutable, so the registry's content was replaced or is being tampered with; " +
		"if the change is expected, delete this pack's entry from " + LockFileName + " and run again"
	if locked.Integrity != now.Integrity {
		return fmt.Errorf("pack: %s:%s changed on the registry: %s pins pack.tar.gz %s, but the registry now serves %s — %s",
			ref.RepositoryRef(), now.ResolvedTag, LockFileName, locked.Integrity, now.Integrity, advice)
	}
	if locked.ManifestIntegrity != "" && locked.ManifestIntegrity != now.ManifestIntegrity {
		return fmt.Errorf("pack: %s:%s changed on the registry: %s pins manifest.json %s, but the registry now serves %s — %s",
			ref.RepositoryRef(), now.ResolvedTag, LockFileName, locked.ManifestIntegrity, now.ManifestIntegrity, advice)
	}
	return nil
}

// checkBundledManifest requires the manifest bundled inside a tarball to say
// the same as the manifest.json the registry served for it. Only the served
// copy carries the tarball digest (a tarball can't contain its own), so that
// field is not compared. Without this binding the conflict pre-check, which
// runs on the served footprint, would vouch for content it never looked at.
func checkBundledManifest(served, bundled *Manifest) error {
	var diff string
	switch {
	case served.Name != bundled.Name || served.Tag != bundled.Tag:
		diff = fmt.Sprintf("the tarball is %s:%s", bundled.Name, bundled.Tag)
	case served.SchemaVersion != bundled.SchemaVersion:
		diff = "schema_version differs"
	case served.Entrypoint != bundled.Entrypoint:
		diff = "entrypoint differs"
	case served.MocklyMinVersion != bundled.MocklyMinVersion:
		diff = "mockly_min_version differs"
	case !sameFootprint(served.Footprint, bundled.Footprint):
		diff = "footprint differs"
	default:
		return nil
	}
	return fmt.Errorf("pack: the registry's manifest.json for %s:%s does not match the manifest inside its pack.tar.gz (%s); refusing to install it",
		served.Name, served.Tag, diff)
}

// sameFootprint compares two footprints by content (a nil and an empty list
// are the same thing once through JSON).
func sameFootprint(a, b Footprint) bool {
	if len(a) != len(b) {
		return false
	}
	for protocol, ea := range a {
		eb, ok := b[protocol]
		if !ok || len(ea) != len(eb) {
			return false
		}
		for i := range ea {
			if ea[i].Port != eb[i].Port || !slices.Equal(ea[i].Paths, eb[i].Paths) || !slices.Equal(ea[i].Services, eb[i].Services) {
				return false
			}
		}
	}
	return true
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
