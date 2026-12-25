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
	// bound.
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
// The caller holds s.mu.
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

// claimForUpstream is markUpstream for callers not holding s.mu.
func (s *Server) claimForUpstream(ref pack.Reference) (packOrigin, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.markUpstream(ref)
}

// upstreamState is the outcome of an upstream index lookup.
type upstreamState int

const (
	upFound       upstreamState = iota // the upstream has the pack; ix is its index
	upNotFound                         // the upstream answered: no such pack
	upStale                            // the upstream is unreachable; ix is the last index seen
	upUnavailable                      // the upstream is unreachable and nothing is cached
)

type indexEntry struct {
	ix    *pack.Index
	state upstreamState
	at    time.Time
}

// mirror is the pull-through side of a Server with an upstream configured.
type mirror struct {
	s      *Server
	cfg    UpstreamConfig
	client *pack.Client
	ttl    time.Duration

	cacheMu sync.Mutex
	cache   map[string]indexEntry // "namespace/name" -> last lookup

	indexFlight flight[indexEntry]
	pullFlight  flight[int]
	pullSlots   chan struct{}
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
	ttl := cfg.IndexTTL
	if ttl == 0 {
		ttl = DefaultIndexTTL
	}
	return &mirror{
		s:         s,
		cfg:       cfg,
		client:    c,
		ttl:       ttl,
		cache:     map[string]indexEntry{},
		pullSlots: make(chan struct{}, maxConcurrentPulls),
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
// maxAge. Concurrent lookups of one pack share a single upstream request,
// which runs to completion even if the request that started it goes away.
func (m *mirror) index(ctx context.Context, ref pack.Reference, maxAge time.Duration) (indexEntry, error) {
	key := ref.Repository()
	m.cacheMu.Lock()
	e, ok := m.cache[key]
	m.cacheMu.Unlock()
	if ok && m.fresh(e, maxAge) {
		return e, nil
	}
	return m.indexFlight.do(ctx, key, m.s.goBackground, func() indexEntry {
		e := m.fetchIndex(ref)
		m.cacheMu.Lock()
		defer m.cacheMu.Unlock()
		if len(m.cache) >= maxCachedIndexes {
			for k, old := range m.cache {
				if !m.fresh(old, m.ttl) {
					delete(m.cache, k)
				}
			}
			for k := range m.cache { // still full: drop arbitrary entries
				if len(m.cache) < maxCachedIndexes {
					break
				}
				delete(m.cache, k)
			}
		}
		m.cache[key] = e
		return e
	})
}

// fresh reports whether e may still be used: a real answer for maxAge, a
// failure only briefly, so the upstream is retried soon without every
// request waiting out a timeout while it is down.
func (m *mirror) fresh(e indexEntry, maxAge time.Duration) bool {
	if e.state == upStale || e.state == upUnavailable {
		maxAge = min(maxAge, upstreamRetryAfter)
	}
	return m.s.now().Sub(e.at) < maxAge
}

func (m *mirror) indexCachePath(ref pack.Reference) string {
	return filepath.Join(m.s.upstreamDir(ref), pack.IndexFileName)
}

// fetchIndex asks the upstream for ref's index, keeping a copy on disk so
// the mirror can still list an upstream pack's versions while the upstream
// is unreachable.
func (m *mirror) fetchIndex(ref pack.Reference) indexEntry {
	ctx, cancel := context.WithTimeout(m.s.ctx, upstreamIndexTimeout)
	defer cancel()
	ix, err := m.client.FetchIndex(ctx, ref)
	if err == nil && ix.Name != ref.Repository() {
		err = fmt.Errorf("upstream served the index of %q", ix.Name)
	}
	at := m.s.now()
	switch {
	case err == nil:
		if data, merr := pack.MarshalIndex(ix); merr == nil {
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
		return indexEntry{state: upNotFound, at: at}
	}
	m.s.log.Warn("upstream index unavailable", "pack", ref.Repository(), "upstream", m.cfg.URL, "err", err)
	data, rerr := os.ReadFile(m.indexCachePath(ref)) //nolint:gosec // grammar-validated segments under storage
	if rerr != nil {
		return indexEntry{state: upUnavailable, at: at}
	}
	var cached pack.Index
	if json.Unmarshal(data, &cached) != nil || cached.Name != ref.Repository() {
		return indexEntry{state: upUnavailable, at: at}
	}
	return indexEntry{ix: &cached, state: upStale, at: at}
}

// serveIndex answers index.json for a pack the upstream may be asked about:
// the upstream's versions plus whatever of it is already mirrored here.
func (m *mirror) serveIndex(w http.ResponseWriter, r *http.Request, ref pack.Reference) {
	s := m.s
	e, err := m.index(r.Context(), ref, m.ttl)
	if err != nil {
		return // the client went away
	}
	if e.state == upFound || e.state == upStale {
		origin, err := s.claimForUpstream(ref)
		if err != nil {
			s.internalError(w, "recording pack origin", err)
			return
		}
		if origin == originLocal {
			// Published here while the upstream was being asked: it is a
			// local pack, and the upstream's answer is not used.
			s.serveFile(w, r, s.layout.VersionFile(ref, "", ""), "application/json")
			return
		}
	}
	local, err := s.layout.ReadIndex(ref.Namespace, ref.Name)
	if err != nil {
		s.internalError(w, "reading index", err)
		return
	}
	// Mirrored versions stay listed whatever the upstream says now: what was
	// pulled is served from here on.
	merged, err := pack.MergeIndex(local, e.ix)
	if err != nil {
		s.internalError(w, "merging index", err)
		return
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
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

// pullThrough makes ref's version available locally by pulling it from the
// upstream, and returns the HTTP status describing the outcome: 200 (stored),
// 404 (the upstream has no such version), 502 (the upstream can't be
// reached or served something unusable) or 503 (the caller went away).
// Concurrent requests for one version share a single pull.
func (m *mirror) pullThrough(ctx context.Context, ref pack.Reference) int {
	e, err := m.index(ctx, ref, m.ttl)
	if err == nil && e.state == upFound && e.ix.Find(ref.Tag) == nil {
		// Not listed — but a version published upstream since the index was
		// cached wouldn't be. Decide on a recent index only.
		e, err = m.index(ctx, ref, upstreamRetryAfter)
	}
	if err != nil {
		return http.StatusServiceUnavailable
	}
	switch e.state {
	case upNotFound:
		return http.StatusNotFound
	case upUnavailable:
		return http.StatusBadGateway
	}
	v := e.ix.Find(ref.Tag)
	if v == nil {
		if e.state == upStale {
			return http.StatusBadGateway // can't tell while the upstream is down
		}
		return http.StatusNotFound
	}
	listed := *v
	status, err := m.pullFlight.do(ctx, ref.Repository()+":"+ref.Tag, m.s.goBackground, func() int {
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
// a file in the staging directory and only read into memory, to be
// validated, once its digest matches and while holding the storage lock —
// so however many versions are being pulled, at most one is in memory.
func (m *mirror) pull(ref pack.Reference, listed pack.IndexVersion) (int, error) {
	s := m.s
	ctx, cancel := context.WithTimeout(s.ctx, pullTimeout)
	defer cancel()
	select {
	case m.pullSlots <- struct{}{}:
		defer func() { <-m.pullSlots }()
	case <-ctx.Done():
		return http.StatusBadGateway, ctx.Err()
	}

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

	staged, err := os.CreateTemp(s.stagingDir(), "pull-*")
	if err != nil {
		return http.StatusBadGateway, err
	}
	defer os.Remove(staged.Name()) //nolint:errcheck // best-effort; staging is emptied at startup
	digest, _, err := m.client.DownloadTarball(ctx, ref, ref.Tag, staged)
	if cerr := staged.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return http.StatusBadGateway, err
	}
	if digest != manifest.Tarball.SHA256 {
		return http.StatusBadGateway, fmt.Errorf("upstream tarball digest %s differs from its manifest's %s", digest, manifest.Tarball.SHA256)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	origin, err := s.markUpstream(ref)
	if err != nil {
		return http.StatusBadGateway, err
	}
	if origin == originLocal {
		// Published here while the pull was running: it is a local pack now.
		return http.StatusNotFound, nil
	}
	tarball, err := os.ReadFile(staged.Name())
	if err != nil {
		return http.StatusBadGateway, err
	}
	if err := s.layout.Import(ref, manifestRaw, infoRaw, tarball, listed.PublishedAt); err != nil {
		return http.StatusBadGateway, err
	}
	s.summaries.invalidate()
	s.log.Info("mirrored", "pack", ref.Repository()+":"+ref.Tag, "sha256", digest, "bytes", len(tarball))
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

// do returns fn's result for key, or ctx's error if ctx ends first — fn
// itself keeps running for the other callers. spawn starts the goroutine.
func (f *flight[T]) do(ctx context.Context, key string, spawn func(func()), fn func() T) (T, error) {
	f.mu.Lock()
	c, running := f.calls[key]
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
