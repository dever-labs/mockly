package registry

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

const (
	// lockFileName is the advisory lock a server holds on its storage
	// directory for as long as it runs.
	lockFileName = ".registry.lock"
	// stagingDirName holds uploads and mirror downloads while they are being
	// received, before they are validated and moved into v1/. It sits inside
	// the storage directory so nothing depends on a writable /tmp, and is
	// emptied at startup.
	stagingDirName = "_staging"
	// transferIdleTimeout is how long an upload may go without delivering a
	// byte before it is abandoned. Uploads have no total time limit.
	transferIdleTimeout = 60 * time.Second
	// readyCacheFor is how long one storage write probe answers /readyz.
	readyCacheFor = time.Second
)

// Server is a pack registry. Create one with New and release it with Close
// (Run and Serve do so themselves).
type Server struct {
	cfg     Config
	layout  pack.Layout
	tokens  []token
	mirror  *mirror // nil unless mirroring an upstream
	log     *slog.Logger
	now     func() time.Time
	metrics *metrics
	lock    *pack.FileLock

	// mu serialises everything that changes what the storage directory
	// holds: publishes, mirror imports and origin markers. It is also what
	// bounds memory: a pack is only ever read into memory to be validated
	// while holding it, so one at a time.
	mu sync.Mutex

	summaries summaryCache
	ready     readyProbe

	// ctx ends when the server is closed; background work (mirror pulls)
	// derives from it and is waited for.
	ctx       context.Context
	cancel    context.CancelFunc
	bg        sync.WaitGroup
	closeOnce sync.Once
}

// New validates cfg, takes exclusive ownership of the storage directory and
// returns a Server. It fails if another registry process holds the storage
// or the directory can't be written. A nil logger discards logs.
func New(cfg Config, log *slog.Logger) (*Server, error) {
	tokens, err := cfg.validate()
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	storage, err := filepath.Abs(cfg.Storage)
	if err != nil {
		return nil, fmt.Errorf("registry: storage: %w", err)
	}
	cfg.Storage = storage
	if err := os.MkdirAll(storage, 0o755); err != nil { //nolint:gosec // served publicly by design
		return nil, fmt.Errorf("registry: creating storage: %w", err)
	}

	// Two processes on one storage directory (a second replica on the same
	// volume, a rolling update that overlaps) would interleave index.json
	// rewrites and lose versions. Fail loudly instead.
	lockPath := filepath.Join(storage, lockFileName)
	lock, err := pack.TryLockFile(lockPath)
	if errors.Is(err, pack.ErrLocked) {
		return nil, fmt.Errorf("registry: storage %s is in use by another registry process (it holds %s); only one may run per storage directory", storage, lockPath)
	}
	if err != nil {
		return nil, fmt.Errorf("registry: storage %s is not writable: %w", storage, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:     cfg,
		layout:  pack.Layout{Root: storage},
		tokens:  tokens,
		log:     log,
		now:     time.Now,
		lock:    lock,
		ctx:     ctx,
		cancel:  cancel,
		metrics: newMetrics(),
	}
	s.metrics.watchReadiness(s.storageWritable)
	if err := s.prepareStorage(); err != nil {
		s.Close()
		return nil, err
	}
	if cfg.Upstream != nil {
		s.mirror = newMirror(s, *cfg.Upstream)
	}
	return s, nil
}

// prepareStorage records the lock holder, proves the directory is writable
// and resets the staging directory. The server already holds the lock, so
// anything in staging was left by a process that is gone.
func (s *Server) prepareStorage() error {
	if f := s.lock.File(); f != nil {
		if err := f.Truncate(0); err == nil {
			_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
		}
	}
	if err := probeWritable(s.cfg.Storage); err != nil {
		return fmt.Errorf("registry: storage %s is not writable: %w", s.cfg.Storage, err)
	}
	staging := s.stagingDir()
	if err := os.RemoveAll(staging); err != nil {
		return fmt.Errorf("registry: clearing %s: %w", staging, err)
	}
	if err := os.Mkdir(staging, 0o700); err != nil {
		return fmt.Errorf("registry: creating %s: %w", staging, err)
	}
	// Whatever a crashed predecessor left half-written is cleared away, and
	// every pack's index is made to agree with its version directories, so
	// reads are repaired too and not only the next publish to each pack.
	if n, err := s.layout.CleanTemps(); err != nil {
		s.log.Warn("removing leftover temporary files", "err", err)
	} else if n > 0 {
		s.log.Info("removed leftover temporary files", "count", n)
	}
	reports, err := s.layout.ReconcileAll()
	if err != nil {
		s.log.Error("reconciling storage", "err", err)
	}
	for i := range reports {
		level := slog.LevelInfo
		if len(reports[i].Missing) > 0 {
			level = slog.LevelError
		}
		s.log.Log(s.ctx, level, "reconciled pack", "report", reports[i].String())
	}
	return nil
}

func (s *Server) stagingDir() string { return filepath.Join(s.cfg.Storage, stagingDirName) }

// Close stops background work and releases the storage directory. It is
// safe to call more than once.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		s.bg.Wait()
		if err := s.lock.Unlock(); err != nil {
			s.log.Warn("releasing the storage lock", "err", err)
		}
	})
}

// Handler returns the registry's HTTP API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)
	if s.cfg.MetricsListen == "" {
		mux.Handle("GET /metrics", s.MetricsHandler())
	}
	mux.HandleFunc("GET /v1/packs/{namespace}/{name}/index.json", s.readable(s.handleIndex))
	mux.HandleFunc("GET /v1/packs/{namespace}/{name}/{tag}/{file}", s.readable(s.handleVersionFile))
	mux.HandleFunc("PUT /v1/packs/{namespace}/{name}/{tag}", s.handlePublish)
	mux.HandleFunc("GET /v1/search", s.readable(s.handleSearch))
	mux.HandleFunc("GET /v1/auth/whoami", s.handleWhoAmI)
	return s.instrument(mux)
}

// Run listens on the configured address and serves until ctx is cancelled,
// then shuts down gracefully.
func (s *Server) Run(ctx context.Context) error {
	addr := s.cfg.Listen
	if addr == "" {
		addr = DefaultListen
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		s.Close()
		return err
	}
	return s.Serve(ctx, ln)
}

// Serve serves on ln (and on metrics_listen, when configured) until ctx is
// cancelled, then stops accepting connections and gives in-flight requests
// the shutdown grace period to finish. A clean drain returns nil; an error
// means the server failed, or requests were still running when the grace
// period ended. Serve closes the Server before returning.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	defer s.Close()
	// net/http's own complaints (TLS handshake failures and the like) go
	// through the same logger, in the same format, as everything else.
	errorLog := slog.NewLogLogger(s.log.Handler(), slog.LevelWarn)
	srv := &http.Server{
		Handler: s.Handler(),
		// Headers must arrive promptly; bodies (uploads) are instead held to
		// an idle timeout by handlePublish, so a large pack on a slow link
		// isn't cut off by a fixed limit.
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      30 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          errorLog,
	}
	servers := []*http.Server{srv}
	errc := make(chan error, 2)
	go func() {
		if s.cfg.TLS != nil {
			errc <- srv.ServeTLS(ln, s.cfg.TLS.CertFile, s.cfg.TLS.KeyFile)
		} else {
			errc <- srv.Serve(ln)
		}
	}()
	metricsAddr := ""
	if s.cfg.MetricsListen != "" {
		mln, err := net.Listen("tcp", s.cfg.MetricsListen)
		if err != nil {
			srv.Close() //nolint:errcheck,gosec // already failing
			return fmt.Errorf("registry: metrics_listen: %w", err)
		}
		metricsAddr = mln.Addr().String()
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", s.MetricsHandler())
		msrv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, WriteTimeout: time.Minute, ErrorLog: errorLog}
		servers = append(servers, msrv)
		go func() { errc <- msrv.Serve(mln) }()
	}
	s.log.Info("registry listening", "addr", ln.Addr().String(), "metrics_addr", metricsAddr, "storage", s.cfg.Storage,
		"mirror_of", s.upstreamURL(), "private", s.cfg.Private, "tls", s.cfg.TLS != nil, "tokens", len(s.tokens))

	select {
	case err := <-errc:
		for _, sv := range servers {
			sv.Close() //nolint:errcheck,gosec // already failing
		}
		return err
	case <-ctx.Done():
	}

	grace := s.cfg.ShutdownGrace
	if grace == 0 {
		grace = DefaultShutdownGrace
	}
	s.log.Info("shutting down", "grace", grace.String())
	shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	var failed error
	for _, sv := range servers {
		if err := sv.Shutdown(shutdownCtx); err != nil {
			sv.Close() //nolint:errcheck,gosec // the grace period is over
			if failed == nil {
				failed = fmt.Errorf("registry: shutdown: requests were still in flight after the %s grace period: %w", grace, err)
			}
		}
	}
	if failed == nil {
		s.log.Info("shutdown complete")
	}
	return failed
}

func (s *Server) upstreamURL() string {
	if s.cfg.Upstream == nil {
		return ""
	}
	return s.cfg.Upstream.URL
}

// ── auth ────────────────────────────────────────────────────────────────

// authenticate returns the token presented on r, or nil if none or unknown.
// The scheme is matched case-insensitively, as RFC 9110 requires.
func (s *Server) authenticate(r *http.Request) *token {
	scheme, raw, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	raw = strings.TrimSpace(raw)
	if !ok || !strings.EqualFold(scheme, "Bearer") || raw == "" {
		return nil
	}
	digest := sha256.Sum256([]byte(raw))
	var found *token
	for i := range s.tokens {
		// Compare against every token so timing doesn't reveal which matched.
		if subtle.ConstantTimeCompare(digest[:], s.tokens[i].digest[:]) == 1 {
			found = &s.tokens[i]
		}
	}
	return found
}

// tokenKey is the context key under which instrument stores the request's
// authenticated *token (nil for anonymous or unknown).
type tokenKey struct{}

// requestToken returns the token r was authenticated with, or nil.
func (s *Server) requestToken(r *http.Request) *token {
	if t, ok := r.Context().Value(tokenKey{}).(*token); ok {
		return t
	}
	return s.authenticate(r) // a handler reached without instrument
}

// readable gates a read endpoint behind a valid token on a private registry.
func (s *Server) readable(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.Private && s.requestToken(r) == nil {
			unauthorized(w, "this registry is private; a token is required")
			return
		}
		h(w, r)
	}
}

func (s *Server) handleWhoAmI(w http.ResponseWriter, r *http.Request) {
	t := s.requestToken(r)
	if t == nil {
		unauthorized(w, "missing or unknown token")
		return
	}
	writeJSON(w, http.StatusOK, pack.Identity{Name: t.name, Publish: t.publish})
}

// ── read path ───────────────────────────────────────────────────────────

// pathRef validates the {namespace}/{name}[/{tag}] path segments. Every
// segment passes the reference grammar, so none can carry "..", a separator
// or anything else that would escape the storage directory.
func pathRef(r *http.Request, withTag bool) (pack.Reference, error) {
	namespace, name, tag := r.PathValue("namespace"), r.PathValue("name"), ""
	if withTag {
		tag = r.PathValue("tag")
	}
	// The grammar below already excludes these; saying so outright keeps the
	// storage layout's own dot-prefixed entries (staging directories, temp
	// files) unreachable whatever the grammar becomes.
	for _, seg := range []string{namespace, name, tag} {
		if strings.HasPrefix(seg, ".") {
			return pack.Reference{}, fmt.Errorf("invalid path segment %q", seg)
		}
	}
	ref, err := pack.NewReference("", namespace, name, tag)
	if err != nil {
		return pack.Reference{}, err
	}
	if withTag && !ref.IsExact() {
		return pack.Reference{}, fmt.Errorf("tag %q is not an exact version", tag)
	}
	return ref, nil
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	ref, err := pathRef(r, false)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-cache")

	if s.mirror != nil {
		mirrored, err := s.mirror.consults(ref)
		if err != nil {
			s.internalError(w, "reading pack origin", err)
			return
		}
		if mirrored {
			s.mirror.serveIndex(w, r, ref)
			return
		}
	}
	// Serve the stored file itself: byte-for-byte what a static host
	// pointed at the same storage would serve.
	s.serveFile(w, r, s.layout.VersionFile(ref, "", ""), "application/json")
}

var versionFiles = map[string]string{
	"manifest.json":  "application/json",
	"info.json":      "application/json",
	pack.TarballName: "application/gzip",
}

// versionComplete reports whether ref's version directory is in place with
// all of its files. Publish and Import build a version in a dot-prefixed
// staging directory and rename it to {tag} only once it is complete, so this
// is true exactly for versions that finished being stored.
func (s *Server) versionComplete(ref pack.Reference) bool {
	for file := range versionFiles {
		fi, err := os.Stat(s.layout.VersionFile(ref, ref.Tag, file))
		if err != nil || !fi.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func (s *Server) handleVersionFile(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	contentType, ok := versionFiles[file]
	if !ok {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	ref, err := pathRef(r, true)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if !s.versionComplete(ref) {
		status := http.StatusNotFound
		if s.mirror != nil {
			mirrored, err := s.mirror.consults(ref)
			if err != nil {
				s.internalError(w, "reading pack origin", err)
				return
			}
			if mirrored {
				status = s.mirror.pullThrough(r.Context(), ref)
			}
		}
		switch {
		case status == http.StatusOK && s.versionComplete(ref):
		case status == http.StatusOK, status == http.StatusNotFound:
			writeError(w, http.StatusNotFound, "no such version")
			return
		default:
			// The cause (and the upstream's address) is in the server log.
			writeError(w, status, "the upstream registry is unavailable; try again later")
			return
		}
	}
	// Versions are immutable, so every file under a tag caches forever.
	if s.cfg.Private {
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	s.serveFile(w, r, s.layout.VersionFile(ref, ref.Tag, file), contentType)
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, p, contentType string) {
	f, err := os.Open(p) //nolint:gosec // p is built from grammar-validated segments under storage
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		s.internalError(w, "opening "+filepath.Base(p), err)
		return
	}
	defer f.Close() //nolint:errcheck // read-only
	fi, err := f.Stat()
	if err != nil {
		s.internalError(w, "stat "+filepath.Base(p), err)
		return
	}
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

// ── search ──────────────────────────────────────────────────────────────

// SearchResponse is the body of GET /v1/search. Total counts every match;
// Results is the page selected by the offset and limit parameters.
type SearchResponse struct {
	Results []pack.IndexSummary `json:"results"`
	Total   int                 `json:"total"`
}

const (
	defaultSearchLimit = 50
	maxSearchLimit     = 200
)

// summaryCache holds every stored pack's search entry in memory, so a search
// doesn't re-read the storage directory. Publishes and mirror imports
// invalidate it; the next search rebuilds it. Nothing else writes the
// storage directory while the server holds its lock.
type summaryCache struct {
	mu    sync.Mutex
	gen   uint64 // bumped by every invalidation
	valid bool
	items []searchItem
}

type searchItem struct {
	summary pack.IndexSummary
	hay     string // lower-cased text the query terms are matched against
}

func (c *summaryCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.valid = false
}

// packSummaries returns the cached search entries, rebuilding them from
// storage if a publish or import happened since they were built.
func (s *Server) packSummaries() ([]searchItem, error) {
	c := &s.summaries
	c.mu.Lock()
	if c.valid {
		items := c.items
		c.mu.Unlock()
		return items, nil
	}
	gen := c.gen
	c.mu.Unlock()

	all, err := s.layout.Summaries()
	if err != nil {
		return nil, err
	}
	items := make([]searchItem, len(all))
	for i, p := range all {
		fields := append(append([]string{p.Name, p.Description, p.Owner}, p.Tags...), p.Protocols...)
		items[i] = searchItem{summary: p, hay: strings.ToLower(strings.Join(fields, " "))}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// A write that landed while storage was being read may or may not be in
	// items; leave the cache invalid so the next search reads again.
	if c.gen == gen {
		c.items, c.valid = items, true
	}
	return items, nil
}

// handleSearch matches every whitespace-separated term of q (case-
// insensitively) against each pack's name, description, owner, tags and
// protocols. An empty q lists everything. Results are sorted by name and
// paged with offset (default 0) and limit (default 50, at most 200). A
// mirror searches what it has stored (its own publishes plus mirrored
// versions), not the upstream.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, offset := defaultSearchLimit, 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, maxSearchLimit)
	}
	if v := q.Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "offset must be a non-negative integer")
			return
		}
		offset = n
	}
	terms := strings.Fields(strings.ToLower(q.Get("q")))

	all, err := s.packSummaries()
	if err != nil {
		s.internalError(w, "listing packs", err)
		return
	}
	resp := SearchResponse{Results: []pack.IndexSummary{}}
	for _, item := range all {
		if !matches(item.hay, terms) {
			continue
		}
		if resp.Total >= offset && len(resp.Results) < limit {
			resp.Results = append(resp.Results, item.summary)
		}
		resp.Total++
	}
	writeJSON(w, http.StatusOK, resp)
}

func matches(hay string, terms []string) bool {
	for _, t := range terms {
		if !strings.Contains(hay, t) {
			return false
		}
	}
	return true
}

// ── helpers ─────────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError is the one shape every error response takes: {"error": "..."}.
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func unauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="mockly-registry"`)
	writeError(w, http.StatusUnauthorized, msg)
}

func (s *Server) internalError(w http.ResponseWriter, what string, err error) {
	s.log.Error(what, "err", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

// probeWritable proves dir can be written by creating and removing a file.
func probeWritable(dir string) error {
	f, err := os.CreateTemp(dir, ".write-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		os.Remove(name) //nolint:errcheck,gosec // already failing
		return err
	}
	return os.Remove(name)
}
