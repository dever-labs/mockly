package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

const (
	// upstreamIndexTimeout bounds one upstream index.json lookup.
	upstreamIndexTimeout = 10 * time.Second
	// upstreamRetryAfter is how soon a failed upstream lookup is retried, and
	// how fresh an index must be to conclude a version doesn't exist (so a
	// version published upstream moments ago isn't hidden for a whole TTL).
	upstreamRetryAfter = 5 * time.Second
	// pullTimeout bounds one whole pull-through of a version.
	pullTimeout = 15 * time.Minute
	// maxConcurrentPulls caps pull-throughs in progress across all packs;
	// further ones wait their turn.
	maxConcurrentPulls = 4
	// maxCachedIndexes caps the in-memory upstream index cache, which
	// anonymous requests for made-up names could otherwise grow without
	// bound. Entries of packs with state on this mirror don't count against
	// being evicted (see cachedIndex.pinned).
	maxCachedIndexes = 4096
	// upstreamDirName holds what the mirror knows about the upstream —
	// origin markers and the last-seen index of each upstream pack. It lives
	// outside v1/ so it is never served as this registry's own content.
	upstreamDirName = "_upstream"
	originFileName  = "origin.json"
)

// packOrigin is which registry a pack name belongs to. A name belongs to
// exactly one side, which is what stops either side shadowing the other
// (dependency confusion): the upstream can't add versions to a local pack,
// and a local publish can't take over an upstream pack.
type packOrigin int

const (
	// originUnknown: nothing is stored for the name.
	originUnknown packOrigin = iota
	// originLocal: the name has versions stored and no origin marker — they
	// were published here. It is never looked up on the upstream.
	originLocal
	// originUpstream: the name has an origin marker — the upstream was seen
	// to have it. It can't be published to here.
	originUpstream
)

// originMarker is the content of an origin marker file. Its presence is what
// counts; the fields are for the operator.
type originMarker struct {
	Upstream  string    `json:"upstream"`
	FirstSeen time.Time `json:"first_seen"`
}

func (s *Server) upstreamDir(ref pack.Reference) string {
	return filepath.Join(s.cfg.Storage, upstreamDirName, "v1", "packs", ref.Namespace, ref.Name)
}

// packOrigin reports which side ref's name belongs to.
//
// The durable record is a marker file, <storage>/_upstream/v1/packs/{ns}/
// {name}/origin.json, written before anything of an upstream pack is stored
// or served. The absence of a marker on a pack that has versions therefore
// means "published here" — which is also how storage written before markers
// existed reads, and the safe way round for it: an unmarked pack is never
// merged with or pulled from the upstream, so at worst a formerly mirrored
// pack stops receiving new upstream versions until an operator marks it.
func (s *Server) packOrigin(ref pack.Reference) (packOrigin, error) {
	_, err := os.Stat(filepath.Join(s.upstreamDir(ref), originFileName))
	switch {
	case err == nil:
		return originUpstream, nil
	case !errors.Is(err, os.ErrNotExist):
		return originUnknown, err
	}
	packDir := filepath.Dir(s.layout.VersionFile(ref, "", ""))
	if _, err := os.Stat(filepath.Join(packDir, pack.IndexFileName)); err == nil {
		return originLocal, nil
	}
	// No index: still local if a version directory is there (a publish that
	// crashed before writing index.json).
	entries, err := os.ReadDir(packDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return originUnknown, err
	}
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			return originLocal, nil
		}
	}
	return originUnknown, nil
}

// markUpstream records that ref's name belongs to the upstream, unless it
// already belongs to one side, and returns which side it now belongs to.
// The caller holds the pack's lock (s.packs).
func (s *Server) markUpstream(ref pack.Reference) (packOrigin, error) {
	origin, err := s.packOrigin(ref)
	if err != nil || origin != originUnknown {
		return origin, err
	}
	data, err := json.Marshal(originMarker{Upstream: s.upstreamURL(), FirstSeen: s.now().UTC()})
	if err != nil {
		return originUnknown, err
	}
	dir := s.upstreamDir(ref)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // nothing secret in it
		return originUnknown, err
	}
	if err := pack.WriteFileAtomic(filepath.Join(dir, originFileName), append(data, '\n')); err != nil {
		return originUnknown, err
	}
	return originUpstream, nil
}

// claimForUpstream is markUpstream for callers not holding the pack's lock.
func (s *Server) claimForUpstream(ref pack.Reference) (packOrigin, error) {
	defer s.packs.lock(ref.Repository())()
	return s.markUpstream(ref)
}

// upstreamState is the outcome of an upstream index lookup.
type upstreamState int

const (
	upFound       upstreamState = iota // the upstream has the pack; ix is its index
	upNotFound                         // the upstream answered: no such pack
	upStale                            // the upstream is unreachable; ix is the last index seen
	upUnavailable                      // the upstream is unreachable and nothing is cached
	upThrottled                        // not asked: too many lookups of unknown names
)

// lookupFresh, as the maxAge of an index lookup, asks the upstream now
// whatever is cached — including a cached "no such pack".
const lookupFresh time.Duration = 0

type indexEntry struct {
	ix    *pack.Index
	state upstreamState
	at    time.Time
}

// cachedIndex is an indexEntry in the mirror's cache.
type cachedIndex struct {
	indexEntry
	used time.Time
	// pinned entries are never evicted: the pack has state on this mirror
	// (an origin marker, and whatever of it was pulled), so its entry is not
	// something a flood of lookups for made-up names may push out.
	pinned bool
	// merged is the index.json served for the pack — this entry's versions
	// plus what is mirrored locally — rendered once per upstream lookup
	// instead of per request. localGen is bumped (and merged dropped) when
	// the local index changes.
	merged   []byte
	localGen uint64
}

// mirror is the pull-through side of a Server with an upstream configured.
type mirror struct {
	s      *Server
	cfg    UpstreamConfig
	client *pack.Client
	ttl    time.Duration
	// retryAfter is how soon a failed upstream lookup is retried, and how
	// fresh an index must be to conclude a version doesn't exist.
	retryAfter time.Duration
	cacheCap   int

	cacheMu sync.Mutex
	cache   map[string]*cachedIndex // "namespace/name" -> last lookup

	// limiter bounds the lookups of names this mirror knows nothing about;
	// lookupSlots bounds upstream index requests in progress.
	limiter     *rateLimiter
	lookupSlots semaphore

	indexFlight flight[indexEntry]
	pullFlight  flight[int]
	pullSlots   semaphore

	merges atomic.Int64 // indexes merged and rendered, for tests
}

func newMirror(s *Server, cfg UpstreamConfig) *mirror {
	base := strings.TrimSuffix(cfg.URL, "/")
	token := ""
	if cfg.TokenEnv != "" {
		token = strings.TrimSpace(os.Getenv(cfg.TokenEnv))
	}
	c := pack.NewClient()
	c.BaseURL = func(string) string { return base }
	c.Token = func(context.Context, string) (string, error) { return token, nil }
	// The upstream is the configured URL and nothing else. A redirect is
	// not followed: an upstream that is hostile, compromised or simply
	// misconfigured could otherwise point this server at any address it can
	// reach (its own loopback, the cluster's internal services) and have
	// the answer stored and served. A 3xx is an upstream failure.
	c.HTTP.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ttl := cfg.IndexTTL
	if ttl == 0 {
		ttl = DefaultIndexTTL
	}
	return &mirror{
		s:           s,
		cfg:         cfg,
		client:      c,
		ttl:         ttl,
		retryAfter:  upstreamRetryAfter,
		cacheCap:    maxCachedIndexes,
		cache:       map[string]*cachedIndex{},
		limiter:     newRateLimiter(orDefault(cfg.MaxLookupsPerSecond, DefaultMaxLookupsPerSecond), func() time.Time { return s.now() }),
		lookupSlots: newSemaphore(orDefault(cfg.MaxConcurrentLookups, DefaultMaxConcurrentLookups)),
		pullSlots:   newSemaphore(maxConcurrentPulls),
	}
}

// consults reports whether the upstream may be asked about ref at all: only
// for a namespace on the allow-list (when one is configured), and never for
// a pack published here — its name must not even be forwarded.
func (m *mirror) consults(ref pack.Reference) (bool, error) {
	if len(m.cfg.Namespaces) > 0 && !matchAny(m.cfg.Namespaces, ref.Namespace) {
		return false, nil
	}
	origin, err := m.s.packOrigin(ref)
	return origin != originLocal, err
}

// index returns the upstream's index for ref, reusing a lookup made within
// maxAge (lookupFresh: none). Concurrent lookups of one pack share a single
// upstream request, which runs to completion even if the request that
// started it goes away.
//
// Lookups of names this mirror has no state for are rate-limited: that is
// what an anonymous client asking for made-up names causes, one upstream
// request per name. Over the limit the answer is the last one seen, however
// old, or upThrottled. Packs with an origin marker — and a lookupFresh,
// which only an authenticated publish asks for — are not limited: they are
// already bounded by the TTL and by the number of real packs.
func (m *mirror) index(ctx context.Context, ref pack.Reference, maxAge time.Duration) (indexEntry, error) {
	key := ref.Repository()
	now := m.s.now()
	m.cacheMu.Lock()
	c, ok := m.cache[key]
	var cached indexEntry
	if ok {
		c.used = now
		cached = c.indexEntry
	}
	m.cacheMu.Unlock()
	if ok && maxAge != lookupFresh && m.fresh(cached, maxAge) {
		return cached, nil
	}
	known := ok && cached.ix != nil
	if !known {
		origin, err := m.s.packOrigin(ref)
		known = err == nil && origin == originUpstream
	}
	// Asked only when this request would start an upstream lookup, not when
	// it joins one already in progress.
	admit := func() bool { return maxAge == lookupFresh || known || m.limiter.allow() }
	e, err := m.indexFlight.do(ctx, key, m.s.goBackground, admit, func() indexEntry {
		// A lookup of this pack may have finished between the look at the
		// cache above and this one starting; its answer will do.
		if maxAge != lookupFresh {
			m.cacheMu.Lock()
			c, ok := m.cache[key]
			var again indexEntry
			if ok {
				again = c.indexEntry
			}
			m.cacheMu.Unlock()
			if ok && m.fresh(again, maxAge) {
				return again
			}
		}
		e := m.fetchIndex(ref)
		m.store(key, e, known)
		return e
	})
	if errors.Is(err, errNotAdmitted) {
		m.s.metrics.lookups.WithLabelValues("throttled").Inc()
		if ok {
			return cached, nil
		}
		return indexEntry{state: upThrottled, at: now}, nil
	}
	return e, err
}

// store puts e in the cache, evicting the least recently used entry that
// isn't pinned once the cache is full.
func (m *mirror) store(key string, e indexEntry, pinned bool) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if old, ok := m.cache[key]; ok {
		pinned = pinned || old.pinned
	} else if len(m.cache) >= m.cacheCap {
		victim, oldest := "", time.Time{}
		for k, c := range m.cache {
			if !c.pinned && (victim == "" || c.used.Before(oldest)) {
				victim, oldest = k, c.used
			}
		}
		if victim != "" {
			delete(m.cache, victim)
		}
		// All pinned: the cache grows by one. It can't grow beyond the
		// number of packs this mirror has stored state for.
	}
	m.cache[key] = &cachedIndex{indexEntry: e, used: m.s.now(), pinned: pinned}
}

// pin marks ref's cache entry as belonging to a pack with local state.
func (m *mirror) pin(ref pack.Reference) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if c, ok := m.cache[ref.Repository()]; ok {
		c.pinned = true
	}
}

// localChanged drops the rendered index of ref's pack: what is stored
// locally for it changed.
func (m *mirror) localChanged(ref pack.Reference) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if c, ok := m.cache[ref.Repository()]; ok {
		c.localGen++
		c.merged = nil
	}
}

// fresh reports whether e may still be used: a real answer for maxAge, a
// failure only briefly, so the upstream is retried soon without every
// request waiting out a timeout while it is down.
func (m *mirror) fresh(e indexEntry, maxAge time.Duration) bool {
	if e.state == upStale || e.state == upUnavailable {
		maxAge = min(maxAge, m.retryAfter)
	}
	return m.s.now().Sub(e.at) < maxAge
}

func (m *mirror) indexCachePath(ref pack.Reference) string {
	return filepath.Join(m.s.upstreamDir(ref), pack.IndexFileName)
}

// sanitizeIndex returns ix without the entries this registry could not
// serve: a tag that isn't an exact version (it could never be requested,
// and would make "latest" unresolvable), a digest that isn't a sha256, or a
// tag listed twice. What an upstream sends is input like any other; it is
// checked before it is stored, merged or served. dropped is how many
// entries were left out.
func sanitizeIndex(ref pack.Reference, ix *pack.Index) (clean *pack.Index, dropped int) {
	// The yank, removal and deprecation flags are kept: the upstream is the
	// authority on its own packs.
	clean = &pack.Index{SchemaVersion: ix.SchemaVersion, Name: ix.Name, Deprecated: ix.Deprecated, Versions: make([]pack.IndexVersion, 0, len(ix.Versions))}
	seen := make(map[string]bool, len(ix.Versions))
	for _, v := range ix.Versions {
		vref, err := pack.NewReference("", ref.Namespace, ref.Name, v.Tag)
		if err != nil || !vref.IsExact() || seen[v.Tag] || (v.SHA256 != "" && !isSHA256Hex(v.SHA256)) {
			dropped++
			continue
		}
		seen[v.Tag] = true
		clean.Versions = append(clean.Versions, v)
	}
	return clean, dropped
}

func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// fetchIndex asks the upstream for ref's index, keeping a copy on disk so
// the mirror can still list an upstream pack's versions while the upstream
// is unreachable.
func (m *mirror) fetchIndex(ref pack.Reference) indexEntry {
	ctx, cancel := context.WithTimeout(m.s.ctx, upstreamIndexTimeout)
	defer cancel()
	var ix *pack.Index
	err := m.lookupSlots.acquire(ctx)
	if err == nil {
		ix, err = m.client.FetchIndex(ctx, ref)
		m.lookupSlots.release()
	}
	if err == nil && ix.Name != ref.Repository() {
		err = fmt.Errorf("upstream served the index of %q", ix.Name)
	}
	at := m.s.now()
	switch {
	case err == nil:
		m.s.metrics.lookups.WithLabelValues("found").Inc()
		ix, dropped := sanitizeIndex(ref, ix)
		if dropped > 0 {
			m.s.log.Warn("upstream index lists versions this registry can't serve; ignoring them", "pack", ref.Repository(), "upstream", m.cfg.URL, "ignored", dropped)
		}
		m.purgeRemoved(ref, ix)
		if data, merr := pack.MarshalIndex(ix); merr == nil && m.s.lock != nil {
			p := m.indexCachePath(ref)
			if old, rerr := os.ReadFile(p); rerr != nil || !bytes.Equal(old, data) { //nolint:gosec // grammar-validated segments under storage
				err := os.MkdirAll(filepath.Dir(p), 0o755) //nolint:gosec // nothing secret in it
				if err == nil {
					err = pack.WriteFileAtomic(p, data)
				}
				if err != nil {
					m.s.log.Warn("caching upstream index", "pack", ref.Repository(), "err", err)
				}
			}
		}
		return indexEntry{ix: ix, state: upFound, at: at}
	case errors.Is(err, pack.ErrNotFound):
		m.s.metrics.lookups.WithLabelValues("not_found").Inc()
		return indexEntry{state: upNotFound, at: at}
	}
	m.s.metrics.lookups.WithLabelValues("error").Inc()
	m.s.log.Warn("upstream index unavailable", "pack", ref.Repository(), "upstream", m.cfg.URL, "err", err)
	data, rerr := os.ReadFile(m.indexCachePath(ref)) //nolint:gosec // grammar-validated segments under storage
	if rerr != nil {
		return indexEntry{state: upUnavailable, at: at}
	}
	var cached pack.Index
	if json.Unmarshal(data, &cached) != nil || cached.Name != ref.Repository() {
		return indexEntry{state: upUnavailable, at: at}
	}
	clean, _ := sanitizeIndex(ref, &cached)
	return indexEntry{ix: clean, state: upStale, at: at}
}

// purgeRemoved deletes this mirror's copy of every version of ref's pack
// that the upstream index ix lists as removed (unless honor_removals is
// off), leaving the same tombstone the upstream has. It runs whenever a
// fresh upstream index arrives, so a removal reaches the mirror within
// index_ttl.
func (m *mirror) purgeRemoved(ref pack.Reference, ix *pack.Index) {
	s := m.s
	if !m.cfg.honorRemovals() || s.lock == nil {
		return
	}
	for _, v := range ix.Versions {
		vref := withTag(ref, v.Tag)
		if !v.Removed || !s.versionComplete(vref) {
			continue
		}
		unlock := s.packs.lock(ref.Repository())
		_, err := s.layout.UpdateState(ref.Namespace, ref.Name, func(_ *pack.Index, st *pack.PackState) error {
			now := s.now().UTC()
			st.Versions[v.Tag] = &pack.VersionState{Yanked: true, Reason: v.YankedReason, At: now, By: "upstream",
				Removed: true, RemovedReason: "removed on the upstream registry", RemovedAt: now, SHA256: v.SHA256, PublishedAt: v.PublishedAt}
			return nil
		})
		if err == nil {
			s.summaries.refresh(s.layout, ref)
			m.localChanged(ref)
		}
		unlock()
		if err != nil {
			s.log.Error("deleting a version the upstream removed", "pack", ref.Repository()+":"+v.Tag, "err", err)
			continue
		}
		if err := s.usage.load(s.cfg.Storage); err != nil {
			s.log.Warn("measuring stored packs after a removal", "err", err)
		}
		s.log.Info("audit", "action", actionRemove, "pack", ref.Repository(), "tag", v.Tag, "token", "", "reason", "removed on the upstream registry: "+v.YankedReason)
	}
}

// throttled answers a request the mirror won't ask the upstream about right
// now.
func throttled(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeError(w, http.StatusTooManyRequests, "too many lookups of unknown packs on the upstream registry; try again shortly")
}

// serveIndex answers index.json for a pack the upstream may be asked about:
// the upstream's versions plus whatever of it is already mirrored here.
func (m *mirror) serveIndex(w http.ResponseWriter, r *http.Request, ref pack.Reference) {
	s := m.s
	e, err := m.index(r.Context(), ref, m.ttl)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "the request was cancelled")
		return // the client went away, or the server is stopping
	}
	if e.state == upThrottled {
		throttled(w)
		return
	}
	key := ref.Repository()
	m.cacheMu.Lock()
	c := m.cache[key]
	var gen uint64
	if c != nil && c.at.Equal(e.at) {
		if c.merged != nil {
			data := c.merged
			m.cacheMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(data)
			return
		}
		gen = c.localGen
	} else {
		c = nil
	}
	m.cacheMu.Unlock()

	if e.state == upFound || e.state == upStale {
		origin, err := s.claimForUpstream(ref)
		if err != nil && s.lock != nil {
			s.internalError(w, "recording pack origin", err)
			return
		}
		if origin == originLocal {
			// Published here while the upstream was being asked: it is a
			// local pack, and the upstream's answer is not used.
			s.serveLocalIndex(w, r, ref)
			return
		}
		m.pin(ref)
	}
	local, err := s.layout.ReadIndex(ref.Namespace, ref.Name)
	if err != nil {
		s.internalError(w, "reading index", err)
		return
	}
	// Mirrored versions stay listed whatever the upstream says now: what was
	// pulled is served from here on.
	m.merges.Add(1)
	merged, dropped, err := pack.MergeIndex(local, e.ix)
	if err != nil {
		s.internalError(w, "merging index", err)
		return
	}
	if !m.cfg.honorRemovals() {
		// A copy pulled before the upstream removed the version is kept and
		// served: listed as yanked, not removed.
		for i := range merged.Versions {
			if v := &merged.Versions[i]; v.Removed && s.versionComplete(withTag(ref, v.Tag)) {
				v.Removed = false
			}
		}
	}
	if dropped > 0 {
		m.s.log.Warn("the merged index would list more versions than clients accept; leaving out the oldest upstream-only versions (they can still be pulled by exact tag)",
			"pack", ref.Repository(), "upstream", m.cfg.URL, "left_out", dropped, "listed", len(merged.Versions))
	}
	if len(merged.Versions) == 0 {
		if e.state == upUnavailable {
			writeError(w, http.StatusBadGateway, "the upstream registry is unavailable; try again later")
			return
		}
		writeError(w, http.StatusNotFound, "no such pack")
		return
	}
	data, err := pack.MarshalIndex(merged)
	if err != nil {
		s.internalError(w, "encoding index", err)
		return
	}
	if c != nil {
		m.cacheMu.Lock()
		// Only if neither the upstream entry nor the local index changed
		// while this was being rendered.
		if cur := m.cache[key]; cur == c && c.localGen == gen {
			c.merged = data
		}
		m.cacheMu.Unlock()
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

// pullThrough makes ref's version available locally by pulling it from the
// upstream, and returns the HTTP status describing the outcome: 200 (stored),
// 404 (the upstream has no such version), 429 (too many lookups of unknown
// names), 502 (the upstream can't be reached or served something unusable),
// 503 (the caller went away, or the server is stopping) or 507 (no room to
// store it). Concurrent requests for one version share a single pull.
func (m *mirror) pullThrough(ctx context.Context, ref pack.Reference) int {
	e, err := m.index(ctx, ref, m.ttl)
	if err == nil && e.state == upFound && e.ix.Find(ref.Tag) == nil {
		// Not listed — but a version published upstream since the index was
		// cached wouldn't be. Decide on a recent index only.
		e, err = m.index(ctx, ref, m.retryAfter)
	}
	if err != nil {
		return http.StatusServiceUnavailable
	}
	switch e.state {
	case upNotFound:
		return http.StatusNotFound
	case upUnavailable:
		return http.StatusBadGateway
	case upThrottled:
		return http.StatusTooManyRequests
	}
	v := e.ix.Find(ref.Tag)
	if v == nil {
		if e.state == upStale {
			return http.StatusBadGateway // can't tell while the upstream is down
		}
		return http.StatusNotFound
	}
	listed := *v
	status, err := m.pullFlight.do(ctx, ref.Repository()+":"+ref.Tag, m.s.goBackground, nil, func() int {
		status, err := m.pull(ref, listed)
		result := "ok"
		switch {
		case status == http.StatusNotFound:
			result = "not_found"
		case err != nil:
			result = "error"
			m.s.log.Warn("mirror pull failed", "pack", ref.Repository()+":"+ref.Tag, "upstream", m.cfg.URL, "err", err)
		}
		m.s.metrics.pulls.WithLabelValues(result).Inc()
		return status
	})
	if err != nil {
		return http.StatusServiceUnavailable
	}
	return status
}

// pull fetches one version from the upstream and stores it, verified, so it
// is served locally (and offline) from then on. The tarball is streamed to
// a file in the staging directory and validated and stored from there
// (ImportFile), never read into memory — however many versions are being
// pulled.
func (m *mirror) pull(ref pack.Reference, listed pack.IndexVersion) (int, error) {
	s := m.s
	if st := s.storageStatus(); !st.acceptsPublishes() {
		return http.StatusInsufficientStorage, errors.New("storage is not writable or low on space")
	}
	ctx, cancel := context.WithTimeout(s.ctx, pullTimeout)
	defer cancel()
	if err := m.pullSlots.acquire(ctx); err != nil {
		return http.StatusServiceUnavailable, err
	}
	defer m.pullSlots.release()

	manifest, manifestRaw, err := m.client.FetchManifest(ctx, ref, ref.Tag)
	if err != nil {
		if errors.Is(err, pack.ErrNotFound) {
			return http.StatusNotFound, err
		}
		return http.StatusBadGateway, err
	}
	if listed.SHA256 != "" && manifest.Tarball.SHA256 != listed.SHA256 {
		return http.StatusBadGateway, fmt.Errorf("upstream manifest digest %s differs from its index's %s", manifest.Tarball.SHA256, listed.SHA256)
	}
	_, infoRaw, err := m.client.FetchInfo(ctx, ref, ref.Tag)
	if err != nil {
		return http.StatusBadGateway, err
	}

	if err := os.MkdirAll(s.stagingDir(), 0o700); err != nil {
		return http.StatusBadGateway, err
	}
	staged, err := os.CreateTemp(s.stagingDir(), "pull-*")
	if err != nil {
		return http.StatusBadGateway, err
	}
	defer os.Remove(staged.Name()) //nolint:errcheck // best-effort; staging is emptied at startup
	digest, size, err := m.client.DownloadTarball(ctx, ref, ref.Tag, staged)
	if cerr := staged.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return http.StatusBadGateway, err
	}
	if digest != manifest.Tarball.SHA256 {
		return http.StatusBadGateway, fmt.Errorf("upstream tarball digest %s differs from its manifest's %s", digest, manifest.Tarball.SHA256)
	}

	defer s.packs.lock(ref.Repository())()
	origin, err := s.markUpstream(ref)
	if err != nil {
		return http.StatusBadGateway, err
	}
	if origin == originLocal {
		// Published here while the pull was running: it is a local pack now.
		return http.StatusNotFound, nil
	}
	stored := func(bool) {}
	if _, err := os.Stat(s.layout.VersionFile(ref, ref.Tag, pack.TarballName)); err != nil {
		if stored, err = s.usage.reserve(ref.Namespace, size); err != nil {
			return http.StatusInsufficientStorage, err
		}
	}
	err = s.layout.ImportFile(ref, manifestRaw, infoRaw, staged.Name(), listed.PublishedAt)
	stored(err == nil)
	if err != nil {
		if storageUnusable(err) {
			return http.StatusInsufficientStorage, err
		}
		return http.StatusBadGateway, err
	}
	s.probe.expire()
	s.summaries.refresh(s.layout, ref)
	m.localChanged(ref)
	m.pin(ref)
	s.log.Info("mirrored", "pack", ref.Repository()+":"+ref.Tag, "sha256", digest, "bytes", size)
	return http.StatusOK, nil
}

// goBackground runs fn on a goroutine that Close waits for.
func (s *Server) goBackground(fn func()) {
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		fn()
	}()
}

// flight deduplicates concurrent calls by key: the first caller's fn runs
// once, on its own goroutine, and everyone asking for the same key meanwhile
// gets its result. (A minimal singleflight; golang.org/x/sync is not a
// direct dependency of this module.)
type flight[T any] struct {
	mu    sync.Mutex
	calls map[string]*flightCall[T]
}

type flightCall[T any] struct {
	done chan struct{}
	val  T
}

// errNotAdmitted is returned by flight.do when no call for the key was in
// progress and admit refused to start one.
var errNotAdmitted = errors.New("not admitted")

// do returns fn's result for key, or ctx's error if ctx ends first — fn
// itself keeps running for the other callers. spawn starts the goroutine.
// admit, if not nil, is asked before a new call is started (never when
// joining one in progress); if it refuses, do returns errNotAdmitted.
func (f *flight[T]) do(ctx context.Context, key string, spawn func(func()), admit func() bool, fn func() T) (T, error) {
	f.mu.Lock()
	c, running := f.calls[key]
	if !running && admit != nil && !admit() {
		f.mu.Unlock()
		var zero T
		return zero, errNotAdmitted
	}
	if !running {
		c = &flightCall[T]{done: make(chan struct{})}
		if f.calls == nil {
			f.calls = map[string]*flightCall[T]{}
		}
		f.calls[key] = c
		spawn(func() {
			defer func() {
				f.mu.Lock()
				delete(f.calls, key)
				f.mu.Unlock()
				close(c.done)
			}()
			c.val = fn()
		})
	}
	f.mu.Unlock()
	select {
	case <-c.done:
		return c.val, nil
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}
