package registry

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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
)

// Server is a pack registry. Create one with New and release it with Close
// (Run and Serve do so themselves).
type Server struct {
	cfg    Config
	layout pack.Layout
	// tokens is the set of accepted tokens in force; a reload replaces it.
	tokens atomic.Pointer[[]token]
	// loaded is the configuration as given to New, before any default was
	// applied: what a reload compares a freshly loaded one against.
	loaded Config
	// reloadMu serialises reloads and guards loader, watchFiles and
	// watchHash.
	reloadMu       sync.Mutex
	loader         ConfigLoader
	watchFiles     []string
	watchHash      [sha256.Size]byte
	reloadEvery    time.Duration
	lastExpiryWarn atomic.Int64 // UnixNano of the last warnTokens
	mirror         *mirror      // nil unless mirroring an upstream
	log            *slog.Logger
	now            func() time.Time
	metrics        *metrics
	// lock is the storage lock. It is nil only for a server that started on
	// storage it could not write (a full or read-only volume): such a
	// server serves reads and never writes.
	lock  *pack.FileLock
	rules timings

	// packs serialises everything that changes what is stored for one pack
	// name — a publish, a mirror import, an origin marker — per pack: two
	// packs never wait for each other. Nothing holds a tarball in memory
	// (uploads and pulls are validated as streams from the staging
	// directory), so no global lock is needed to bound memory either.
	packs keyedMutex

	summaries summaryCache
	// damaged holds the "namespace/name:tag" of every version a reconcile
	// found damaged (pack.Reconcile's Damaged): its tarball is not the one
	// its manifest.json names, so it is not served (see handleVersionFile).
	damaged   sync.Map
	usage     usage
	probe     storageProbe
	slots     uploadSlots
	receiving receiving
	listener  atomic.Pointer[limitListener]
	// spaceReserved is the bytes the uploads in flight may still write to
	// the volume (their declared sizes), counted against min_free_bytes
	// when another upload asks to start.
	spaceReserved atomic.Int64

	// ctx ends when the server is closed; background work (mirror pulls)
	// derives from it and is waited for.
	ctx       context.Context
	cancel    context.CancelFunc
	bg        sync.WaitGroup
	closeOnce sync.Once
}

// New validates cfg, takes exclusive ownership of the storage directory,
// repairs what a crashed predecessor left behind and returns a Server. It
// fails if another registry process holds the storage, or if the directory
// can't be written because of how it is set up (wrong owner, wrong path).
// A volume that is full or mounted read-only is different: the server
// starts, logs the fact at error level, serves reads and refuses publishes
// — an outage of publishing must not become an outage of fetching. A nil
// logger discards logs.
func New(cfg Config, log *slog.Logger) (*Server, error) {
	loaded := cfg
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
	readOnly := func(what string, err error) bool {
		if !storageUnusable(err) {
			return false
		}
		if probeReadable(storage) != nil {
			return false
		}
		log.Error("storage can't be written: serving reads only, every publish will be refused", "storage", storage, "while", what, "err", err)
		return true
	}
	degraded := false
	if err := os.MkdirAll(storage, 0o755); err != nil { //nolint:gosec // served publicly by design
		if !readOnly("creating it", err) {
			return nil, fmt.Errorf("registry: creating storage: %w", err)
		}
		degraded = true
	}

	// Two processes on one storage directory (a second replica on the same
	// volume, a rolling update that overlaps) would interleave index.json
	// rewrites and lose versions. Fail loudly instead.
	lockPath := filepath.Join(storage, lockFileName)
	lock, err := pack.TryLockFile(lockPath)
	switch {
	case errors.Is(err, pack.ErrLocked):
		return nil, fmt.Errorf("registry: storage %s is in use by another registry process (it holds %s); only one may run per storage directory", storage, lockPath)
	case err != nil && readOnly("taking the storage lock", err):
		lock, degraded = nil, true
	case err != nil:
		return nil, fmt.Errorf("registry: storage %s is not writable: %w", storage, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		cfg:         cfg,
		loaded:      loaded,
		reloadEvery: DefaultReloadInterval,
		layout:      pack.Layout{Root: storage},
		log:         log,
		now:         time.Now,
		lock:        lock,
		ctx:         ctx,
		cancel:      cancel,
		metrics:     newMetrics(),
		rules: timings{
			idle:       transferIdleTimeout,
			rateWindow: transferRateWindow,
			minRate:    cfg.minTransferRate(),
			maxUpload:  cfg.maxUploadDuration(),
			bodyWait:   readHeaderTimeout,
		},
		slots: uploadSlots{max: cfg.maxUploads(), perToken: cfg.maxUploadsPerToken()},
		usage: usage{maxTotal: int64(cfg.MaxStorageBytes), maxPerNS: int64(cfg.MaxNamespaceBytes)},
	}
	if lock != nil {
		if err := s.prepareStorage(); err != nil {
			if !readOnly("preparing it", err) {
				s.Close()
				return nil, err
			}
			degraded = true
		}
	}
	if err := s.summaries.load(s.layout); err != nil {
		s.Close()
		return nil, fmt.Errorf("registry: listing stored packs: %w", err)
	}
	if err := s.usage.load(storage); err != nil {
		s.Close()
		return nil, fmt.Errorf("registry: measuring stored packs: %w", err)
	}
	s.tokens.Store(&tokens)
	s.watchHash = s.hashWatched()
	s.metrics.lastReload.SetToCurrentTime()
	s.metrics.watchServer(s)
	s.warnTokens(tokens)
	if cfg.Upstream != nil {
		s.mirror = newMirror(s, *cfg.Upstream)
	}
	if st := s.storageStatus(); !degraded && st.lowSpace {
		log.Error("storage is below min_free_bytes: publishes will be refused until space is freed",
			"storage", storage, "free_bytes", st.free, "min_free_bytes", cfg.minFreeBytes())
	}
	return s, nil
}

// prepareStorage records the lock holder, resets the staging directory,
// proves the directory is writable and repairs the stored packs. The server
// already holds the lock, so anything in staging — and any temporary file
// anywhere — was left by a process that is gone.
func (s *Server) prepareStorage() error {
	if f := s.lock.File(); f != nil {
		if err := f.Truncate(0); err == nil {
			_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
		}
	}
	removeStaleProbes(s.cfg.Storage)
	// Clearing comes first: on a volume that filled up, it is what frees
	// the space the rest needs.
	staging := s.stagingDir()
	if err := os.RemoveAll(staging); err != nil {
		return fmt.Errorf("registry: clearing %s: %w", staging, err)
	}
	if n, err := s.layout.CleanTemps(); err != nil {
		s.log.Warn("removing leftover temporary files", "err", err)
	} else if n > 0 {
		s.log.Info("removed leftover temporary files", "count", n)
	}
	var failed error
	if err := os.Mkdir(staging, 0o700); err != nil {
		failed = fmt.Errorf("registry: creating %s: %w", staging, err)
	} else if err := probeWritable(s.cfg.Storage); err != nil {
		failed = fmt.Errorf("registry: storage %s is not writable: %w", s.cfg.Storage, err)
	}
	// Every pack's index is made to agree with its version directories, so
	// reads are repaired too and not only the next publish to each pack.
	// (Also on a volume that can't be written: the report is still worth
	// having, and each pack that can't be repaired is logged.)
	reports, err := s.layout.ReconcileAll()
	if err != nil {
		s.log.Error("reconciling storage", "err", err)
	}
	for i := range reports {
		s.logReconciled(&reports[i])
	}
	return failed
}

// logReconciled reports what a reconcile of one pack found: at error level
// when versions the index lists are missing from disk (they resolve but
// can't be downloaded until they are published again), when the index
// stated another digest than a version's tarball has (it was corrected:
// clients that pinned the index's digest now get a mismatch — the storage
// was changed behind the registry's back) or when a version's tarball is
// not the one its manifest.json names (damaged: it is no longer served), at
// warn level when something else had to be repaired.
func (s *Server) logReconciled(r *pack.ReconcileReport) {
	if !r.Notable() {
		return
	}
	for _, tag := range r.Damaged {
		s.damaged.Store(r.Pack+":"+tag, true)
	}
	level := slog.LevelWarn
	if len(r.Missing) > 0 || len(r.Corrected) > 0 || len(r.Damaged) > 0 {
		level = slog.LevelError
	}
	s.log.Log(s.ctx, level, "reconciled pack", "pack", r.Pack, "report", r.String(),
		"indexed", len(r.Added), "missing", len(r.Missing), "corrected", len(r.Corrected), "damaged", len(r.Damaged),
		"incomplete", len(r.Incomplete), "index_rewritten", r.Rewritten)
}

func (s *Server) stagingDir() string { return filepath.Join(s.cfg.Storage, stagingDirName) }

// Close stops background work and releases the storage directory. It is
// safe to call more than once.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.cancel()
		s.bg.Wait()
		if s.lock == nil {
			return
		}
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
	if s.cfg.metricsOnMain() {
		mux.Handle("GET /metrics", s.MetricsHandler())
	}
	mux.HandleFunc("GET /v1/packs/{namespace}/{name}/index.json", s.readable(s.handleIndex))
	mux.HandleFunc("GET /v1/packs/{namespace}/{name}/{tag}/{file}", s.readable(s.handleVersionFile))
	mux.HandleFunc("PUT /v1/packs/{namespace}/{name}/{tag}", s.handlePublish)
	mux.HandleFunc("DELETE /v1/packs/{namespace}/{name}/{tag}", s.handleRemove)
	mux.HandleFunc("PUT /v1/packs/{namespace}/{name}/{tag}/yank", s.handleYank)
	mux.HandleFunc("DELETE /v1/packs/{namespace}/{name}/{tag}/yank", s.handleUnyank)
	mux.HandleFunc("PUT /v1/packs/{namespace}/{name}/_deprecation", s.handleDeprecate)
	mux.HandleFunc("DELETE /v1/packs/{namespace}/{name}/_deprecation", s.handleUndeprecate)
	mux.HandleFunc("GET /v1/search", s.readable(s.handleSearch))
	mux.HandleFunc("GET /v1/auth/whoami", s.handleWhoAmI)
	return s.instrument(mux)
}

// OpsHandler returns what the separate metrics listener serves: /metrics,
// and the same /healthz and /readyz as the main listener, so probes and
// scrapes can use a port that isn't exposed with the registry and isn't
// subject to its connection cap.
func (s *Server) OpsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", s.MetricsHandler())
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

// Run listens on the configured address and serves until ctx is cancelled,
// then shuts down gracefully.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.listenAddr())
	if err != nil {
		s.Close()
		return err
	}
	return s.Serve(ctx, ln)
}

// Serve serves on ln (and on metrics_listen, when it is an address) until
// ctx is cancelled, then shuts down:
//
//   - nothing new is accepted, and idle connections are closed;
//   - uploads being received are cut off at once and answered 503 with
//     Retry-After — publishing is idempotent, the client retries, and one
//     slow upload must not hold every rollout for the whole grace period;
//     an upload that is already in and being stored is finished;
//   - mirror pulls in progress are cancelled (the next request for the
//     version starts one again);
//   - downloads in progress get shutdown_grace to finish, after which their
//     connections are closed, with a warning in the log.
//
// A shutdown is not an error: Serve returns nil once it is done, however it
// went. It returns an error only if a listener failed. Serve closes the
// Server before returning.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	defer s.Close()
	// net/http's own complaints (TLS handshake failures and the like) go
	// through the same logger, in the same format, as everything else.
	errorLog := slog.NewLogLogger(s.log.Handler(), slog.LevelWarn)
	limited := &limitListener{Listener: ln, max: int64(s.cfg.maxConnections()), rejected: s.metrics.connRejected.Inc}
	s.listener.Store(limited)
	srv := &http.Server{
		Handler: s.Handler(),
		// Headers must arrive promptly. Bodies and responses have no fixed
		// time limit — a large pack on a slow link is fine — and are held
		// to the transfer rules instead: see statusWriter (responses) and
		// uploadBody (uploads).
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       keepAliveTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          errorLog,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, c)
		},
	}
	servers := []*http.Server{srv}
	errc := make(chan error, 2)
	go func() {
		if s.cfg.TLS != nil {
			errc <- srv.ServeTLS(limited, s.cfg.TLS.CertFile, s.cfg.TLS.KeyFile)
		} else {
			errc <- srv.Serve(limited)
		}
	}()
	metricsAddr := ""
	if addr := s.cfg.metricsAddr(); addr != "" {
		mln, err := net.Listen("tcp", addr)
		if err != nil {
			srv.Close() //nolint:errcheck,gosec // already failing
			return fmt.Errorf("registry: metrics_listen: %w", err)
		}
		metricsAddr = mln.Addr().String()
		msrv := &http.Server{
			Handler: s.OpsHandler(), ReadHeaderTimeout: readHeaderTimeout, ReadTimeout: time.Minute,
			WriteTimeout: time.Minute, IdleTimeout: keepAliveTimeout, MaxHeaderBytes: maxHeaderBytes, ErrorLog: errorLog,
		}
		servers = append(servers, msrv)
		go func() { errc <- msrv.Serve(mln) }()
	}
	metricsOn := metricsAddr
	if s.cfg.metricsOnMain() {
		metricsOn = MetricsOnMain
	}
	s.watchConfig()
	s.log.Info("registry listening", "addr", ln.Addr().String(), "metrics_addr", metricsAddr, "metrics", metricsOn, "storage", s.cfg.Storage,
		"mirror_of", s.upstreamURL(), "private", s.cfg.Private, "tls", s.cfg.TLS != nil, "tokens", len(s.tokenList()),
		"max_connections", s.cfg.maxConnections(), "max_concurrent_uploads", s.cfg.maxUploads())

	select {
	case err := <-errc:
		for _, sv := range servers {
			sv.Close() //nolint:errcheck,gosec // already failing
		}
		return err
	case <-ctx.Done():
	}

	grace := s.cfg.shutdownGrace()
	interrupted := s.receiving.shutdown()
	s.log.Info("shutting down", "grace", grace.String(), "uploads_interrupted", interrupted)
	// Mirror pulls and upstream lookups stop now; requests waiting on them
	// are answered at once.
	s.cancel()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	var wg sync.WaitGroup
	var cut atomic.Bool
	for _, sv := range servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := sv.Shutdown(shutdownCtx); err != nil {
				cut.Store(true)
				sv.Close() //nolint:errcheck,gosec // the grace period is over
			}
		}()
	}
	wg.Wait()
	if cut.Load() {
		// A rollout is not an error: whoever was still downloading retries.
		s.log.Warn("shutdown: closed the connections still open after the grace period", "grace", grace.String())
	}
	s.log.Info("shutdown complete")
	return nil
}

func (s *Server) upstreamURL() string {
	if s.cfg.Upstream == nil {
		return ""
	}
	return s.cfg.Upstream.URL
}

// ── auth ────────────────────────────────────────────────────────────────

// tokenKey is the context key under which instrument stores the request's
// authState.
type tokenKey struct{}

// readable gates a read endpoint behind a valid token on a private registry,
// and keeps a token to the namespaces it may read there: any other namespace
// is answered 404, exactly as if it held nothing, so its pack names don't
// leak.
func (s *Server) readable(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.Private {
			t := s.requestToken(r)
			if t == nil {
				s.unauthorizedRequest(w, r, "this registry is private; a token is required")
				return
			}
			if ns := r.PathValue("namespace"); ns != "" && !t.mayRead(ns) {
				msg := "not found"
				if r.PathValue("file") != "" {
					msg = "no such version"
				}
				writeError(w, http.StatusNotFound, msg)
				return
			}
		}
		h(w, r)
	}
}

// mayRead reports whether r may see namespace (in search results).
func (s *Server) mayRead(r *http.Request, namespace string) bool {
	if !s.cfg.Private {
		return true
	}
	t := s.requestToken(r)
	return t != nil && t.mayRead(namespace)
}

func (s *Server) handleWhoAmI(w http.ResponseWriter, r *http.Request) {
	t := s.requestToken(r)
	if t == nil {
		s.unauthorizedRequest(w, r, "missing or unknown token")
		return
	}
	id := pack.Identity{Name: t.name, Publish: t.publish, Admin: t.admin}
	if s.cfg.Private && t.read != nil {
		// What it reads besides its publish namespaces; an empty list says
		// "only those".
		id.Read = append([]string{}, t.read...)
	}
	if !t.expires.IsZero() {
		at := t.expires.UTC()
		id.Expires = &at
	}
	writeJSON(w, http.StatusOK, id)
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
	s.serveLocalIndex(w, r, ref)
}

// serveLocalIndex serves a pack's stored index.json itself: byte-for-byte
// what a static host pointed at the same storage would serve. An index that
// is visibly damaged — empty, or not one JSON object from its first byte to
// its last (a truncated write) — is reconciled from the version directories
// first, so a damaged file costs one repair instead of failing every read
// until the next publish or restart.
func (s *Server) serveLocalIndex(w http.ResponseWriter, r *http.Request, ref pack.Reference) {
	p := s.layout.VersionFile(ref, "", "")
	if s.lock != nil && indexLooksDamaged(p) {
		unlock := s.packs.lock(ref.Repository())
		report, err := s.layout.Reconcile(ref.Namespace, ref.Name)
		if err != nil {
			s.log.Error("reconciling a damaged index", "pack", ref.Repository(), "err", err)
		} else {
			s.logReconciled(report)
			s.summaries.refresh(s.layout, ref)
		}
		unlock()
	}
	s.serveFile(w, r, p, "application/json")
}

// indexLooksDamaged reports whether the index.json at p exists and is not,
// at a glance, a JSON object: it costs two one-byte reads, not a parse.
func indexLooksDamaged(p string) bool {
	f, err := os.Open(p) //nolint:gosec // p is built from grammar-validated segments under storage
	if err != nil {
		return false // missing is not damaged: there is no such pack
	}
	defer f.Close() //nolint:errcheck // read-only
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if fi.Size() < 2 {
		return true
	}
	var first [1]byte
	if _, err := f.ReadAt(first[:], 0); err != nil || first[0] != '{' {
		return true
	}
	// The last byte that isn't whitespace, within the final few.
	tail := make([]byte, min(fi.Size(), 16))
	if _, err := f.ReadAt(tail, fi.Size()-int64(len(tail))); err != nil {
		return true
	}
	return !strings.HasSuffix(strings.TrimRight(string(tail), " \t\r\n"), "}")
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
		// A removed version's files are gone for good: say so, and why,
		// rather than "no such version" (or pulling it on a mirror).
		if reason, removed := s.removedVersion(r, ref); removed {
			gone(w, ref, reason)
			return
		}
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
		case status == http.StatusTooManyRequests:
			throttled(w)
			return
		case status == http.StatusInsufficientStorage:
			writeError(w, status, "the registry can't store this version right now (its storage is full or not writable)")
			return
		case status == http.StatusServiceUnavailable:
			w.Header().Set("Retry-After", retryAfterBusy)
			writeError(w, status, "the request was cancelled; try again")
			return
		default:
			// The cause (and the upstream's address) is in the server log.
			writeError(w, status, "the upstream registry is unavailable; try again later")
			return
		}
	}
	if _, damaged := s.damaged.Load(ref.Repository() + ":" + ref.Tag); damaged && file == pack.TarballName {
		// Logged (at error level) when the reconcile found it; serving the
		// bytes would hand out content nobody published.
		writeError(w, http.StatusInternalServerError, "this version's stored tarball is damaged (it does not match its manifest); the registry operator has to restore it")
		return
	}
	// Versions are immutable, so every file under a tag caches forever. The
	// header goes on the response only once nothing above refused it; an
	// error that serveFile answers replaces it (writeError sets no-store).
	if s.cfg.Private {
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	if file == pack.TarballName {
		// A download, never something to render: the name is built from
		// grammar-validated segments ([a-z0-9._-] and a semver tag).
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s-%s.tar.gz"`, ref.Namespace, ref.Name, ref.Tag))
	}
	s.serveFile(w, r, s.layout.VersionFile(ref, ref.Tag, file), contentType)
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, p, contentType string) {
	f, err := os.Open(p) //nolint:gosec // p is built from grammar-validated segments under storage
	if notThere(err) {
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
	if !fi.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

// notThere reports whether err from opening a path means nothing can exist
// under that name: it doesn't exist, a parent is not a directory, or the
// name is longer than the filesystem allows. (The reference grammar caps
// segments well below any filesystem's limit; this is the safety net that
// keeps a name the grammar lets through from becoming a 500 and an error
// log line per anonymous request.)
func notThere(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENAMETOOLONG) || errors.Is(err, syscall.ENOTDIR)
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
	// maxSearchQuery and maxSearchTerms bound the work one (anonymous)
	// search can ask for: every term is matched against every pack.
	maxSearchQuery = 256
	maxSearchTerms = 8
)

// handleSearch matches every whitespace-separated term of q (case-
// insensitively) against each pack's name, description, owner, tags and
// protocols. An empty q lists everything. q may be at most 256 bytes and
// eight distinct terms (400 beyond that). Results are sorted by name and
// paged with offset (default 0) and limit (default 50, at most 200). A
// mirror searches what it has stored (its own publishes plus mirrored
// versions), not the upstream. Searches are answered from memory.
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
	query := q.Get("q")
	if len(query) > maxSearchQuery {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("q must be at most %d bytes", maxSearchQuery))
		return
	}
	var terms []string
	for _, term := range strings.Fields(strings.ToLower(query)) {
		if !slices.Contains(terms, term) {
			terms = append(terms, term)
		}
	}
	if len(terms) > maxSearchTerms {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("q must have at most %d terms", maxSearchTerms))
		return
	}

	resp := SearchResponse{Results: []pack.IndexSummary{}}
	for _, item := range s.summaries.all() {
		if ns, _, _ := strings.Cut(item.summary.Name, "/"); !s.mayRead(r, ns) {
			continue
		}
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
// No error is cacheable: it replaces whatever Cache-Control the handler set
// for the success it expected (an immutable version file, a no-cache index),
// so a shared cache never keeps answering an error after it is fixed.
func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Cache-Control", "no-store")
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
