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

// upstreamIndexTimeout bounds the live upstream index lookup a mirror makes
// on each index.json request before falling back to its cached copy.
const upstreamIndexTimeout = 10 * time.Second

// Server is a pack registry. Create one with New.
type Server struct {
	cfg      Config
	layout   pack.Layout
	tokens   []token
	upstream *pack.Client // nil unless mirroring
	log      *slog.Logger
	now      func() time.Time

	// mu serialises writes to the layout (publish and mirror imports), which
	// read-check-write index.json.
	mu sync.Mutex
}

// New validates cfg and returns a Server. A nil logger discards logs.
func New(cfg Config, log *slog.Logger) (*Server, error) {
	tokens, err := cfg.validate()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.Storage, 0o755); err != nil {
		return nil, fmt.Errorf("registry: creating storage: %w", err)
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Server{
		cfg:    cfg,
		layout: pack.Layout{Root: cfg.Storage},
		tokens: tokens,
		log:    log,
		now:    time.Now,
	}
	if up := cfg.Upstream; up != nil {
		base := strings.TrimSuffix(up.URL, "/")
		c := pack.NewClient()
		c.BaseURL = func(string) string { return base }
		c.Token = func(string) (string, error) {
			if up.TokenEnv == "" {
				return "", nil
			}
			return strings.TrimSpace(os.Getenv(up.TokenEnv)), nil
		}
		s.upstream = c
	}
	return s, nil
}

// Handler returns the registry's HTTP API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /v1/packs/{namespace}/{name}/index.json", s.readable(s.handleIndex))
	mux.HandleFunc("GET /v1/packs/{namespace}/{name}/{tag}/{file}", s.readable(s.handleVersionFile))
	mux.HandleFunc("PUT /v1/packs/{namespace}/{name}/{tag}", s.handlePublish)
	mux.HandleFunc("GET /v1/search", s.readable(s.handleSearch))
	mux.HandleFunc("GET /v1/auth/whoami", s.handleWhoAmI)
	return mux
}

// Run serves until ctx is cancelled, then shuts down gracefully.
func (s *Server) Run(ctx context.Context) error {
	addr := s.cfg.Listen
	if addr == "" {
		addr = DefaultListen
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.Serve(ctx, ln)
}

// Serve serves on ln until ctx is cancelled.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      10 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	errc := make(chan error, 1)
	go func() {
		if s.cfg.TLS != nil {
			errc <- srv.ServeTLS(ln, s.cfg.TLS.CertFile, s.cfg.TLS.KeyFile)
		} else {
			errc <- srv.Serve(ln)
		}
	}()
	s.log.Info("registry listening", "addr", ln.Addr().String(), "storage", s.cfg.Storage,
		"mirror_of", s.upstreamURL(), "private", s.cfg.Private, "tokens", len(s.tokens))
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

func (s *Server) upstreamURL() string {
	if s.cfg.Upstream == nil {
		return ""
	}
	return s.cfg.Upstream.URL
}

// ── auth ────────────────────────────────────────────────────────────────

// authenticate returns the token presented on r, or nil if none or unknown.
func (s *Server) authenticate(r *http.Request) *token {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || raw == "" {
		return nil
	}
	digest := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	var found *token
	for i := range s.tokens {
		// Compare against every token so timing doesn't reveal which matched.
		if subtle.ConstantTimeCompare(digest[:], s.tokens[i].digest[:]) == 1 {
			found = &s.tokens[i]
		}
	}
	return found
}

// readable gates a read endpoint behind a valid token on a private registry.
func (s *Server) readable(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.Private && s.authenticate(r) == nil {
			unauthorized(w, "this registry is private; a token is required")
			return
		}
		h(w, r)
	}
}

func (s *Server) handleWhoAmI(w http.ResponseWriter, r *http.Request) {
	t := s.authenticate(r)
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
	tag := ""
	if withTag {
		tag = r.PathValue("tag")
	}
	ref, err := pack.NewReference("", r.PathValue("namespace"), r.PathValue("name"), tag)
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

	if s.upstream == nil {
		// Serve the stored file itself: byte-for-byte what a static host
		// pointed at the same storage would serve.
		s.serveFile(w, r, s.layout.VersionFile(ref, "", ""), "application/json")
		return
	}

	local, err := s.layout.ReadIndex(ref.Namespace, ref.Name)
	if err != nil {
		s.internalError(w, "reading index", err)
		return
	}
	up := s.upstreamIndex(r.Context(), ref)
	merged, err := pack.MergeIndex(local, up)
	if err != nil {
		s.internalError(w, "merging index", err)
		return
	}
	if len(merged.Versions) == 0 {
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

var versionFiles = map[string]string{
	"manifest.json":  "application/json",
	"info.json":      "application/json",
	pack.TarballName: "application/gzip",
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
	p := s.layout.VersionFile(ref, ref.Tag, file)
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) && s.upstream != nil {
		if status, err := s.pull(r.Context(), ref); err != nil {
			if status == http.StatusNotFound {
				writeError(w, status, "no such version")
			} else {
				s.log.Warn("mirror pull failed", "ref", ref.Repository()+":"+ref.Tag, "err", err)
				writeError(w, status, "fetching from upstream: "+err.Error())
			}
			return
		}
	}
	// Versions are immutable, so every file under a tag caches forever.
	if s.cfg.Private {
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	s.serveFile(w, r, p, contentType)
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

// ── mirror ──────────────────────────────────────────────────────────────

// upstreamIndexPath caches the last upstream index.json seen for a pack, so
// a mirror keeps answering index requests while the upstream is unreachable.
// It lives outside v1/ so it's never served as this registry's own content.
func (s *Server) upstreamIndexPath(ref pack.Reference) string {
	return filepath.Join(s.cfg.Storage, "_upstream", "v1", "packs", ref.Namespace, ref.Name, pack.IndexFileName)
}

// upstreamIndex returns the upstream's index for ref — live when reachable
// (refreshing the cached copy), else the cached copy — or nil if the
// upstream has no such pack or nothing is cached.
func (s *Server) upstreamIndex(ctx context.Context, ref pack.Reference) *pack.Index {
	ctx, cancel := context.WithTimeout(ctx, upstreamIndexTimeout)
	defer cancel()
	ix, err := s.upstream.FetchIndex(ctx, ref)
	switch {
	case err == nil:
		if data, merr := pack.MarshalIndex(ix); merr == nil {
			p := s.upstreamIndexPath(ref)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err == nil {
				if err := writeFileAtomic(p, data); err != nil {
					s.log.Warn("caching upstream index", "err", err)
				}
			}
		}
		return ix
	case errors.Is(err, pack.ErrNotFound):
		return nil
	default:
		s.log.Warn("upstream index unavailable, using cached copy", "pack", ref.Repository(), "err", err)
		data, rerr := os.ReadFile(s.upstreamIndexPath(ref))
		if rerr != nil {
			return nil
		}
		var cached pack.Index
		if json.Unmarshal(data, &cached) != nil {
			return nil
		}
		return &cached
	}
}

// pull fetches one version from the upstream and stores it, verified, so it
// is served locally (and offline) from then on. It returns the HTTP status to
// answer with on failure.
func (s *Server) pull(ctx context.Context, ref pack.Reference) (int, error) {
	m, manifestRaw, err := s.upstream.FetchManifest(ctx, ref, ref.Tag)
	if err != nil {
		if errors.Is(err, pack.ErrNotFound) {
			return http.StatusNotFound, err
		}
		return http.StatusBadGateway, err
	}
	_, infoRaw, err := s.upstream.FetchInfo(ctx, ref, ref.Tag)
	if err != nil {
		return http.StatusBadGateway, err
	}
	tarball, err := s.upstream.FetchTarball(ctx, ref, ref.Tag)
	if err != nil {
		return http.StatusBadGateway, err
	}
	publishedAt := s.now()
	if ix := s.upstreamIndex(ctx, ref); ix != nil {
		if v := ix.Find(ref.Tag); v != nil {
			publishedAt = v.PublishedAt
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.layout.Import(ref, manifestRaw, infoRaw, tarball, publishedAt); err != nil {
		return http.StatusBadGateway, err
	}
	s.log.Info("mirrored", "pack", ref.Repository()+":"+ref.Tag, "sha256", m.Tarball.SHA256)
	return http.StatusOK, nil
}

// ── publish ─────────────────────────────────────────────────────────────

func (s *Server) handlePublish(w http.ResponseWriter, r *http.Request) {
	t := s.authenticate(r)
	if t == nil {
		unauthorized(w, "publishing requires a token")
		return
	}
	ref, err := pathRef(r, true)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !t.mayPublish(ref.Namespace) {
		writeError(w, http.StatusForbidden, fmt.Sprintf("token %q may not publish to namespace %q", t.name, ref.Namespace))
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, pack.MaxTarballBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("pack is over the %d-byte limit", pack.MaxTarballBytes))
			return
		}
		writeError(w, http.StatusBadRequest, "reading upload: "+err.Error())
		return
	}

	s.mu.Lock()
	ix, err := s.layout.ReadIndex(ref.Namespace, ref.Name)
	existed := err == nil && ix.Find(ref.Tag) != nil
	if err == nil {
		_, err = s.layout.Publish(ref, body, s.now())
	}
	s.mu.Unlock()

	switch {
	case errors.Is(err, pack.ErrVersionExists):
		writeError(w, http.StatusConflict, fmt.Sprintf("%s:%s is already published with different content; versions are immutable", ref.Repository(), ref.Tag))
		return
	case errors.Is(err, pack.ErrInvalidPack):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		s.internalError(w, "publishing", err)
		return
	}

	status := http.StatusCreated
	if existed {
		status = http.StatusOK
	} else {
		s.log.Info("published", "pack", ref.Repository()+":"+ref.Tag, "token", t.name, "bytes", len(body))
	}
	manifest, err := os.ReadFile(s.layout.VersionFile(ref, ref.Tag, "manifest.json"))
	if err != nil {
		s.internalError(w, "reading manifest", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Location", "/v1/packs/"+ref.Namespace+"/"+ref.Name+"/"+ref.Tag+"/manifest.json")
	w.WriteHeader(status)
	_, _ = w.Write(manifest)
}

// ── search ──────────────────────────────────────────────────────────────

// SearchResponse is the body of GET /v1/search.
type SearchResponse struct {
	Results []pack.PackSummary `json:"results"`
	Total   int                `json:"total"`
}

const (
	defaultSearchLimit = 50
	maxSearchLimit     = 200
)

// handleSearch matches every whitespace-separated term of q (case-
// insensitively) against each pack's name, description, owner, tags and
// protocols. An empty q lists everything. A mirror searches what it has
// stored (its own publishes plus mirrored versions), not the upstream.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	limit := defaultSearchLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, maxSearchLimit)
	}
	terms := strings.Fields(strings.ToLower(r.URL.Query().Get("q")))

	all, err := s.layout.Summaries()
	if err != nil {
		s.internalError(w, "listing packs", err)
		return
	}
	resp := SearchResponse{Results: []pack.PackSummary{}}
	for _, p := range all {
		if !matches(p, terms) {
			continue
		}
		resp.Total++
		if len(resp.Results) < limit {
			resp.Results = append(resp.Results, p)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func matches(p pack.PackSummary, terms []string) bool {
	hay := strings.ToLower(strings.Join(append(append([]string{p.Name, p.Description, p.Owner}, p.Tags...), p.Protocols...), " "))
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

// writeFileAtomic writes via a temp file + rename.
func writeFileAtomic(p string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after a successful rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close() //nolint:errcheck,gosec // already failing
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}
