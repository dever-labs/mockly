package pack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	// lock: the lock must exist and cover every declared pack, and everything
	// used is verified against the digests it pins. A pack that has to be
	// downloaded is checked against them as always; one already in the cache
	// is not taken on trust either — its kept tarball must still have the
	// pinned digest and its extracted files must be exactly that tarball's
	// content (see CachedPack.Verify).
	//
	// Nor is the cache trusted to stay as it was found. The packs a frozen
	// Install returns are private snapshots: each Installed.Pack.Dir is a
	// fresh directory, readable by the current user only, holding the files
	// of the pinned tarball as extracted in the very pass that checked its
	// digest. They exist until the Installer is closed (see
	// Installer.Close), which the caller must do once nothing reads them
	// any more.
	ModeFrozen
)

// Installer resolves, pre-checks, downloads, verifies and caches packs.
type Installer struct {
	Client *Client
	// Concurrency bounds parallel registry requests (default 8).
	Concurrency int
	// Log, if set, receives one-line notes about things Install did that the
	// user should know but that are not errors: every change to what an
	// existing mockly.lock pins ("mockly.lock: pinned <ref> at <version>" for
	// a pack it had no entry for, "mockly.lock: <ref>: <old> → <new>" for one
	// that moved), and a lock entry gaining its manifest digest. It may be
	// called from several goroutines, one call at a time. Callers that write
	// the lock should set it: it is the only notice anybody gets.
	Log func(msg string)

	logMu sync.Mutex

	snapMu    sync.Mutex
	snapshots *snapshotSet // of ModeFrozen installs; nil until the first
}

// Close removes the private snapshots this Installer's ModeFrozen installs
// returned (see ModeFrozen): after it, the Dir of those packs is gone —
// including those of an Install that failed halfway. Packs from the other
// modes live in the shared cache and are not affected. Close is safe to
// call more than once, and on an Installer that never ran a frozen install;
// the Installer can be used again afterwards.
//
// A process that exits without calling it leaves its snapshots behind; the
// next frozen install, by any process, removes them.
func (in *Installer) Close() error {
	in.snapMu.Lock()
	defer in.snapMu.Unlock()
	if in.snapshots == nil {
		return nil
	}
	err := in.snapshots.close()
	in.snapshots = nil
	return err
}

// snapshot returns a private copy of the cached pack p, whose tarball must
// have the digest integrity.
func (in *Installer) snapshot(p *CachedPack, integrity string) (*CachedPack, error) {
	in.snapMu.Lock()
	defer in.snapMu.Unlock()
	if in.snapshots == nil {
		set, err := newSnapshotSet()
		if err != nil {
			return nil, err
		}
		in.snapshots = set
	}
	return in.snapshots.add(p, integrity)
}

func (in *Installer) note(format string, args ...any) {
	if in.Log == nil {
		return
	}
	in.logMu.Lock()
	defer in.logMu.Unlock()
	in.Log(fmt.Sprintf(format, args...))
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
	// resolves or fetches packs — by `mockly config validate`, and by
	// `mockly start --offline` and `mockly fetch --offline`.
	Offline bool
	// OfflineAdvice ends the NotAvailableOfflineError of an Offline install:
	// what to do about a pack it can't provide. Empty means the advice for a
	// running `mockly start --watch` (see offlineAdvice).
	OfflineAdvice string
	// NoLockUpdate lists host/namespace/name refs whose lock entries Install
	// must leave exactly as they are, even though it resolves, fetches and
	// caches those packs — for an ad-hoc `mockly fetch <ref>` of a pack that
	// mockly.yaml declares, which must not re-pin the project.
	NoLockUpdate map[string]bool
	// Prune drops the lock entries of packs that are not among the specs —
	// packs removed from packs:, and the untracked extras earlier versions
	// of `mockly fetch <ref>` recorded — so the returned lock pins exactly
	// what is declared. For `mockly fetch` and `mockly update`, which are
	// run against the whole packs: list. Ignored in ModeFrozen, which never
	// changes the lock.
	Prune bool
	// DenyYanked refuses a version that is yanked — pinned exactly, or in the
	// lock — instead of only warning about it. It costs an index.json
	// request per pack even when the lock and the cache would need none.
	DenyYanked bool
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
	locked    *LockEntry  // the lock entry the digests came from; nil when freshly resolved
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
//  3. per uncached pack, concurrently: download pack.tar.gz straight into
//     the cache's staging area (never into memory), verify its digest
//     against the lock / manifest, validate and extract it as a stream,
//     require the manifest bundled inside to be the one the registry served
//     (so the footprint that was pre-checked is the footprint that gets
//     installed), and move it into the cache.
//
// A pack whose manifest states a mockly_min_version newer than the running
// binary is refused (see CheckMinVersion).
func (in *Installer) Install(ctx context.Context, specs []Spec, lock *LockFile, opts InstallOptions) ([]Installed, *LockFile, error) {
	if lock == nil {
		if opts.Mode == ModeFrozen {
			return nil, nil, (*LockFile)(nil).CheckDrift(nil)
		}
		lock = &LockFile{Version: LockVersion}
	}
	for _, s := range specs {
		if err := checkLockedHost(lock, s, specs); err != nil {
			return nil, nil, err
		}
	}
	if opts.Mode == ModeFrozen {
		refs := make([]Reference, len(specs))
		for i, s := range specs {
			refs[i] = s.Ref
		}
		if err := lock.CheckDrift(refs); err != nil {
			return nil, nil, err
		}
		// Not an error: earlier versions of mockly recorded every ad-hoc
		// `mockly fetch <ref>` here, and a committed lock with such an
		// entry must keep working under --frozen-lockfile.
		for _, e := range lock.Extras(refs) {
			in.note("warning: %s pins %s, which mockly.yaml does not declare; it is ignored — run `mockly fetch` to drop it from %s",
				LockFileName, e.Ref, LockFileName)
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
			var err error
			if p, err = in.fetch(ctx, r); err != nil {
				return err
			}
		}
		label := r.spec.Ref.RepositoryRef() + ":" + r.entry.ResolvedTag
		if opts.Mode == ModeFrozen {
			// Whether it was just downloaded or found in the cache: what is
			// handed out is a private copy, extracted from the pinned
			// tarball, not the shared directory that was verified.
			snap, err := in.snapshot(p, r.entry.Integrity)
			if err != nil {
				return fmt.Errorf("pack: %s: making a private copy of the pack %s pins as %s: %w — if the cache was modified, run `mockly cache clean` to fetch it again",
					label, LockFileName, r.entry.Integrity, err)
			}
			// (It is the tarball with the pinned digest, which resolve or
			// fetch has already established to be this pack and version.)
			p = snap
		}
		if err := CheckMinVersion(p.Manifest, label); err != nil {
			return err
		}
		out[i] = Installed{Spec: r.spec, Entry: r.entry, Pack: p}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	// Whatever changes in a lock that already pinned something is said out
	// loud: a pack that had no entry (it was just added to mockly.yaml — or
	// its entry was lost) and a pack that now resolves to another version.
	// A lock being created has nothing to compare with.
	hadEntries := len(lock.Packs) > 0
	for _, o := range out {
		if opts.NoLockUpdate[o.Entry.Ref] {
			continue
		}
		switch prev := lock.Find(o.Entry.Ref); {
		case prev == nil && hadEntries:
			in.note("%s: pinned %s at %s", LockFileName, o.Entry.Ref, o.Entry.ResolvedTag)
		case prev != nil && prev.ResolvedTag != o.Entry.ResolvedTag:
			in.note("%s: %s: %s → %s", LockFileName, o.Entry.Ref, prev.ResolvedTag, o.Entry.ResolvedTag)
		}
		lock.Upsert(o.Entry)
	}
	if opts.Prune && opts.Mode != ModeFrozen {
		declared := make([]Reference, len(specs))
		for i, s := range specs {
			declared[i] = s.Ref
		}
		if extras := lock.Extras(declared); len(extras) > 0 {
			kept := make([]LockEntry, 0, len(lock.Packs)-len(extras))
			for _, e := range lock.Packs {
				if !slices.ContainsFunc(extras, func(x LockEntry) bool { return x.Ref == e.Ref }) {
					kept = append(kept, e)
				}
			}
			for _, e := range extras {
				in.note("%s: dropped %s (%s), which mockly.yaml does not declare", LockFileName, e.Ref, e.ResolvedTag)
			}
			lock.Packs = kept
		}
	}
	return out, lock, nil
}

// fetch runs stage 3 for one pack: download, verify, extract, cache.
func (in *Installer) fetch(ctx context.Context, r *resolved) (*CachedPack, error) {
	ref, tag := r.spec.Ref, r.entry.ResolvedTag
	p, err := storeCached(ctx, r.entry.Integrity,
		func(dst string) (string, error) {
			f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // cache files are not secret
			if err != nil {
				return "", err
			}
			sum, _, err := in.Client.DownloadTarball(ctx, ref, tag, f)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			return sum, err
		},
		func(a *ArchiveInfo) error {
			if r.served == nil {
				return nil
			}
			return checkBundledManifest(r.served, a.Manifest)
		})
	var mismatch *IntegrityError
	switch {
	case err == nil:
		return p, nil
	case errors.As(err, &mismatch) && r.locked != nil:
		// The manifest still matched the lock (or the lock doesn't pin
		// one), but the tarball is not the one that was locked.
		return nil, changedOnRegistry(ref, tag, TarballName, mismatch.Want, mismatch.Got)
	case errors.As(err, &mismatch):
		return nil, fmt.Errorf("pack: %s:%s: the registry's %s is not the one its own %s names (%w); refusing to install it",
			ref.RepositoryRef(), tag, TarballName, manifestFileName, err)
	}
	return nil, fmt.Errorf("pack: %s:%s: %w", ref.RepositoryRef(), tag, err)
}

// resolve runs stage 1 for one spec.
func (in *Installer) resolve(ctx context.Context, spec Spec, locked *LockEntry, opts InstallOptions) (*resolved, error) {
	ref := spec.Ref
	reresolve := opts.Mode == ModeUpdate && (len(opts.Update) == 0 || opts.Update[ref.RepositoryRef()])
	useLock := locked != nil && locked.Tag == ref.Tag && !reresolve

	if useLock {
		label := ref.RepositoryRef() + ":" + locked.ResolvedTag
		// Fully offline when the pinned tarball is already cached.
		cached, err := LoadCached(locked.Integrity)
		if err != nil {
			return nil, err
		}
		if cached != nil && opts.Mode == ModeFrozen {
			// Frozen means verified against the lock, not against whatever
			// the cache directory says about itself.
			if err := cached.Verify(); err != nil {
				return nil, fmt.Errorf("pack: %s: the cached copy in %s is not what %s pins as %s (%w); it was modified after it was downloaded — run `mockly cache clean` to fetch it again",
					label, filepath.Dir(cached.Dir), LockFileName, locked.Integrity, err)
			}
		}
		if cached != nil {
			// The cache is keyed by digest alone; make sure what the lock
			// pins under this pack's name really is this pack.
			if cached.Manifest.Name != ref.Repository() || cached.Manifest.Tag != locked.ResolvedTag {
				return nil, fmt.Errorf("pack: %s pins %s:%s to %s, but that tarball is %s:%s",
					LockFileName, ref.RepositoryRef(), locked.ResolvedTag, locked.Integrity, cached.Manifest.Name, cached.Manifest.Tag)
			}
			if err := CheckMinVersion(cached.Manifest, label); err != nil {
				return nil, err
			}
			// A warm cache makes no request — unless yanked versions are to
			// be refused, which only the index can tell.
			if opts.DenyYanked && !opts.Offline {
				if err := in.checkYanked(ref, locked.ResolvedTag, in.indexBestEffort(ctx, ref), true, true); err != nil {
					return nil, err
				}
			}
			return &resolved{spec: spec, entry: *locked, footprint: cached.Manifest.Footprint, cached: cached, locked: locked}, nil
		}
		if opts.Offline {
			return nil, &NotAvailableOfflineError{Ref: label, Reason: "is not in the local cache", Advice: opts.OfflineAdvice}
		}
		// The network is used anyway: say if the pinned version was yanked
		// (never an error, frozen or not, unless DenyYanked). A removed one
		// fails below, with the registry's 410 and its reason.
		if err := in.checkYanked(ref, locked.ResolvedTag, in.indexBestEffort(ctx, ref), true, opts.DenyYanked); err != nil {
			return nil, err
		}

		raw, err := in.Client.fetchManifestBytes(ctx, ref, locked.ResolvedTag)
		if err != nil {
			return nil, err
		}
		// The pinned digest is checked on the raw bytes before anything
		// parses them.
		served := DigestBytes(raw)
		if locked.ManifestIntegrity != "" && served != locked.ManifestIntegrity {
			return nil, changedOnRegistry(ref, locked.ResolvedTag, manifestFileName, locked.ManifestIntegrity, served)
		}
		m, err := parseServedManifest(ref, locked.ResolvedTag, raw)
		if err != nil {
			return nil, err
		}
		if now := FormatIntegrity(m.Tarball.SHA256); now != locked.Integrity {
			return nil, changedOnRegistry(ref, locked.ResolvedTag, TarballName, locked.Integrity, now)
		}
		if err := CheckMinVersion(m, label); err != nil {
			return nil, err
		}
		entry := *locked
		if locked.ManifestIntegrity == "" && opts.Mode != ModeFrozen && !opts.NoLockUpdate[ref.RepositoryRef()] {
			// An entry written without a manifest digest (by hand, or by an
			// early version) is simply not pinned on that side yet. Its
			// tarball digest is, and binds the manifest through the
			// bundled-manifest check; record the manifest's now.
			entry.ManifestIntegrity = served
			in.note("%s: %s had no manifest_integrity for this pack; recorded %s", label, LockFileName, served)
		}
		return &resolved{spec: spec, entry: entry, footprint: m.Footprint, served: m, locked: locked}, nil
	}

	// Unreachable for ModeFrozen: CheckDrift guaranteed a matching entry.
	if opts.Offline {
		return nil, &NotAvailableOfflineError{Ref: ref.String(), Reason: "is not pinned in " + LockFileName, Advice: opts.OfflineAdvice}
	}
	tag := ref.Tag
	var ix *Index
	if !ref.IsExact() {
		var err error
		if ix, err = in.Client.FetchIndex(ctx, ref); err != nil {
			return nil, err
		}
	} else {
		// Only to tell whether the pinned version is yanked or removed.
		ix = in.indexBestEffort(ctx, ref)
	}
	if ix != nil {
		var err error
		tag, err = ResolveIndex(ref, ix)
		switch {
		case err == nil:
		case ref.IsExact() && errors.Is(err, errNotListed):
			tag = ref.Tag // not listed (a mirror may leave old versions out): asked for directly
		default:
			return nil, fmt.Errorf("pack: %s: %w", ref, err)
		}
		if err := in.checkYanked(ref, tag, ix, false, opts.DenyYanked); err != nil {
			return nil, err
		}
	}
	label := ref.RepositoryRef() + ":" + tag
	raw, err := in.Client.fetchManifestBytes(ctx, ref, tag)
	if err != nil {
		return nil, err
	}
	entry := LockEntry{
		Ref:               ref.RepositoryRef(),
		Tag:               ref.Tag,
		ResolvedTag:       tag,
		ManifestIntegrity: DigestBytes(raw),
	}
	// Published versions are immutable. Resolving to the version the lock
	// already pins must therefore find the content it pins — whatever the
	// mode, and whether we got here through `mockly update` or an edited tag.
	// The manifest digest is compared before the manifest is parsed.
	samePin := locked != nil && locked.ResolvedTag == tag
	if samePin && locked.ManifestIntegrity != "" && locked.ManifestIntegrity != entry.ManifestIntegrity {
		return nil, changedOnRegistry(ref, tag, manifestFileName, locked.ManifestIntegrity, entry.ManifestIntegrity)
	}
	m, err := parseServedManifest(ref, tag, raw)
	if err != nil {
		return nil, err
	}
	entry.Integrity = FormatIntegrity(m.Tarball.SHA256)
	if samePin {
		// With a pinned manifest this can't differ any more (the manifest
		// names the tarball); it is what holds for an entry that pins the
		// tarball only.
		if locked.Integrity != entry.Integrity {
			return nil, changedOnRegistry(ref, tag, TarballName, locked.Integrity, entry.Integrity)
		}
		if locked.ManifestIntegrity == "" && !opts.NoLockUpdate[ref.RepositoryRef()] {
			in.note("%s: %s had no manifest_integrity for this pack; recorded %s", label, LockFileName, entry.ManifestIntegrity)
		}
	}
	if err := CheckMinVersion(m, label); err != nil {
		return nil, err
	}
	cached, err := LoadCached(entry.Integrity)
	if err != nil {
		return nil, err
	}
	if cached != nil {
		if err := checkBundledManifest(m, cached.Manifest); err != nil {
			return nil, fmt.Errorf("pack: %s: %w", label, err)
		}
	}
	r := &resolved{spec: spec, entry: entry, footprint: m.Footprint, served: m, cached: cached}
	if samePin {
		r.locked = locked
	}
	return r, nil
}

// checkLockedHost refuses to resolve a pack from another registry than the
// one mockly.lock pins it from, when the only reason is that the default
// registry host changed. A ref written without a host means "the default
// registry", and lock entries record the host that was at the time — so a
// lock written with MOCKLY_DEFAULT_REGISTRY_HOST set has no entry for the
// same ref read without it (or the other way round). Treating that as "not
// locked yet" would silently fetch the pack from a different registry, and
// under --frozen-lockfile report a perfectly good lock as incomplete.
//
// An entry that another declared spec claims (declared lists every spec of
// the install) is that pack's pin, not a stale one of this ref: the same
// namespace/name may be declared from two registries at once.
func checkLockedHost(lock *LockFile, s Spec, declared []Spec) error {
	if !s.HostImplicit || lock.Find(s.Ref.RepositoryRef()) != nil {
		return nil
	}
	suffix := "/" + s.Ref.Repository()
	for _, e := range lock.Packs {
		host, ok := strings.CutSuffix(e.Ref, suffix)
		if !ok || host == s.Ref.Host || strings.Contains(host, "/") {
			continue
		}
		if slices.ContainsFunc(declared, func(d Spec) bool { return d.Ref.RepositoryRef() == e.Ref }) {
			continue
		}
		now := "the built-in default registry"
		if os.Getenv(defaultHostEnv) != "" {
			now = "the default registry set by " + defaultHostEnv
		}
		return fmt.Errorf("pack: %s is declared without a registry host, which now means %s (%s), but %s pins it from %s. "+
			"Refusing to resolve it from a different registry than the one that was locked: set %s=%s to use the locked one, "+
			"or write the host in the ref (%s%s) so it no longer depends on the default; to switch registries on purpose, remove the %s entry from %s",
			s.Ref.Repository(), s.Ref.Host, now, LockFileName, host,
			defaultHostEnv, host, host, suffix, e.Ref, LockFileName)
	}
	return nil
}

// NotAvailableOfflineError is what an offline Install returns for a pack it
// cannot provide without the network: one that is not pinned in mockly.lock,
// or is pinned but not (validly) in the local cache.
type NotAvailableOfflineError struct {
	Ref    string // the pack, as host/namespace/name:tag
	Reason string // "is not in the local cache" / "is not pinned in mockly.lock"
	Advice string // what to do about it; "" for offlineAdvice
}

func (e *NotAvailableOfflineError) Error() string {
	advice := e.Advice
	if advice == "" {
		advice = offlineAdvice
	}
	return fmt.Sprintf("pack: %s %s: %s", e.Ref, e.Reason, advice)
}

// OfflineFlagAdvice is the OfflineAdvice of an install run with --offline.
const OfflineFlagAdvice = "--offline never uses the network, so run `mockly fetch` without --offline first (or restore the cache)"

// offlineAdvice ends the errors for a pack an offline Install can't provide —
// one added to packs: (or re-tagged) while `mockly start --watch` is running.
const offlineAdvice = "a running mockly never resolves or fetches packs, so restart it " +
	"(or run `mockly fetch` and save the config again)"

// changedOnRegistry is the error for a registry now serving different
// content for a version than mockly.lock recorded for it — the go.sum rule:
// a pinned version never silently changes underneath you. Every path that
// can notice (a cold-cache start, a frozen install, `mockly update`, an
// ad-hoc fetch) words it the same way.
func changedOnRegistry(ref Reference, tag, file, pinned, served string) error {
	return fmt.Errorf("pack: %s:%s changed on the registry: %s pins %s %s, but the registry now serves %s — "+
		"published versions are immutable, so the registry's content was replaced or is being tampered with; "+
		"if the change is expected, delete this pack's entry from %s and run again",
		ref.RepositoryRef(), tag, LockFileName, file, pinned, served, LockFileName)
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
