package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// ── logging ─────────────────────────────────────────────────────────────

func parseLogFormat(format string) (string, error) {
	switch format {
	case "", "text":
		return "text", nil
	case "json":
		return "json", nil
	}
	return "", fmt.Errorf("registry: log_format %q must be text or json", format)
}

func parseLogLevel(level string) (slog.Level, error) {
	switch strings.ToLower(level) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("registry: log_level %q must be debug, info, warn or error", level)
}

// NewLogger returns the logger a registry configured with cfg writes to w:
// slog's text handler, or its JSON handler (one object per line, with
// "time", "level" and "msg" fields) for log_format: json.
func NewLogger(cfg Config, w io.Writer) (*slog.Logger, error) {
	format, err := parseLogFormat(cfg.LogFormat)
	if err != nil {
		return nil, err
	}
	level, err := parseLogLevel(cfg.LogLevel)
	if err != nil {
		return nil, err
	}
	opts := &slog.HandlerOptions{Level: level}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	}
	return slog.New(slog.NewTextHandler(w, opts)), nil
}

// ── metrics ─────────────────────────────────────────────────────────────

// metrics are the registry's Prometheus collectors, on a registry of their
// own rather than the process-global default.
type metrics struct {
	registry     *prometheus.Registry
	requests     *prometheus.CounterVec
	duration     *prometheus.HistogramVec
	publishes    *prometheus.CounterVec
	pulls        *prometheus.CounterVec
	lookups      *prometheus.CounterVec
	aborted      *prometheus.CounterVec
	throttled    *prometheus.CounterVec
	connRejected prometheus.Counter
	uploads      prometheus.Gauge
	reloads      *prometheus.CounterVec
	lastReload   prometheus.Gauge
	packActions  *prometheus.CounterVec
}

func newMetrics() *metrics {
	m := &metrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mockly_registry_http_requests_total",
			Help: "HTTP requests served, by method, route pattern and status code.",
		}, []string{"method", "route", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "mockly_registry_http_request_duration_seconds",
			Help:    "Time to serve an HTTP request, by method, route pattern and status code.",
			Buckets: []float64{.005, .025, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 300},
		}, []string{"method", "route", "status"}),
		publishes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mockly_registry_publishes_total",
			Help: "Publish requests, by result.",
		}, []string{"result"}),
		pulls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mockly_registry_mirror_pulls_total",
			Help: "Pull-throughs of a version from the upstream registry, by result.",
		}, []string{"result"}),
		lookups: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mockly_registry_mirror_index_lookups_total",
			Help: "Upstream index.json lookups by a mirror, by result (found, not_found, error, throttled).",
		}, []string{"result"}),
		aborted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mockly_registry_transfers_aborted_total",
			Help: "Transfers the server cut off, by direction (upload, download) and reason (idle: no bytes for 60s; slow: below min_transfer_rate; duration: over max_upload_duration; shutdown).",
		}, []string{"direction", "reason"}),
		throttled: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mockly_registry_uploads_throttled_total",
			Help: "Publishes answered 429 because every upload slot was taken, by the limit that was hit (token: max_concurrent_uploads_per_token; server: max_concurrent_uploads).",
		}, []string{"limit"}),
		connRejected: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "mockly_registry_connections_rejected_total",
			Help: "Connections closed on arrival because max_connections were already open on the main listener.",
		}),
		uploads: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "mockly_registry_uploads_in_flight",
			Help: "Publishes holding an upload slot (being received or stored).",
		}),
		reloads: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mockly_registry_config_reloads_total",
			Help: "Reloads of the tokens (on SIGHUP, or a change of the config file or tokens_file), by outcome (success; error: the configuration could not be used and the tokens in force were kept).",
		}, []string{"outcome"}),
		lastReload: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "mockly_registry_config_last_reload_success_timestamp_seconds",
			Help: "When the tokens were last loaded successfully (at startup or by a reload), as a Unix time.",
		}),
	}
	m.packActions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "mockly_registry_pack_actions_total",
		Help: "Yank, unyank, deprecate, undeprecate and remove requests, by action and outcome (changed, unchanged, unauthorized, forbidden, not_found, conflict, invalid, error).",
	}, []string{"action", "outcome"})
	m.registry.MustRegister(m.packActions)
	m.reloads.WithLabelValues(reloadSuccess)
	m.reloads.WithLabelValues(reloadError)
	m.registry.MustRegister(m.requests, m.duration, m.publishes, m.pulls, m.lookups, m.aborted, m.throttled, m.connRejected, m.uploads,
		m.reloads, m.lastReload)
	return m
}

func boolGauge(ok bool) float64 {
	if ok {
		return 1
	}
	return 0
}

// watchServer exports what is read from the Server on scrape: the state of
// its storage (looked at most once per readyCacheFor) and what it holds.
func (m *metrics) watchServer(s *Server) {
	m.registry.MustRegister(newTokenExpiryCollector(s))
	gauge := func(name, help string, value func() float64) {
		m.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help}, value))
	}
	gauge("mockly_registry_storage_ready",
		"1 if the registry is fully operational: its storage directory can be read and written and has at least min_free_bytes free, so reads are served and publishes are accepted. 0 means degraded: see mockly_registry_storage_readable (reads, which is what /readyz reports), mockly_registry_storage_writable and mockly_registry_storage_free_bytes for which part.",
		func() float64 { return boolGauge(s.storageStatus().acceptsPublishes()) })
	gauge("mockly_registry_storage_readable",
		"1 if the storage directory can be read, so packs can be served. This is what GET /readyz reports with its status code.",
		func() float64 { return boolGauge(s.storageStatus().readErr == nil) })
	gauge("mockly_registry_storage_writable",
		"1 if a file can be created in the storage directory. 0 on a read-only or completely full volume: publishes are refused, reads still work.",
		func() float64 { return boolGauge(s.storageStatus().writeErr == nil) })
	gauge("mockly_registry_storage_free_bytes",
		"Bytes available to the registry on the volume holding the storage directory (0 where that can't be measured). Publishes are refused with 507 below min_free_bytes.",
		func() float64 { return float64(s.storageStatus().free) })
	gauge("mockly_registry_storage_total_bytes",
		"Size in bytes of the volume holding the storage directory (0 where that can't be measured).",
		func() float64 { return float64(s.storageStatus().total) })
	gauge("mockly_registry_storage_min_free_bytes",
		"The configured min_free_bytes (0 if the check is disabled).",
		func() float64 { return float64(s.cfg.minFreeBytes()) })
	gauge("mockly_registry_stored_bytes",
		"Total size in bytes of the stored pack tarballs (what max_storage_bytes limits).",
		func() float64 { return float64(s.usage.totalBytes()) })
	gauge("mockly_registry_packs",
		"Packs stored.",
		func() float64 { return float64(len(s.summaries.all())) })
	gauge("mockly_registry_versions",
		"Pack versions stored (as listed by the packs' indexes).",
		func() float64 { return float64(s.summaries.versions.Load()) })
	gauge("mockly_registry_connections_open",
		"Connections open on the main listener (at most max_connections).",
		func() float64 {
			if l := s.listener.Load(); l != nil {
				return float64(l.open.Load())
			}
			return 0
		})
}

// MetricsHandler serves the registry's metrics in the Prometheus text
// format. Where it is mounted, if anywhere, is decided by metrics_listen.
func (s *Server) MetricsHandler() http.Handler {
	return promhttp.HandlerFor(s.metrics.registry, promhttp.HandlerOpts{})
}

// ── health ──────────────────────────────────────────────────────────────

// handleHealth is the liveness probe: the process is up and serving.
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok\n")
}

// ReadyResponse is the body of GET /readyz.
type ReadyResponse struct {
	// Status is "ready" (reads are served and publishes accepted),
	// "degraded" (reads are served, publishes are refused) or "unavailable"
	// (the storage directory can't be read; the response is a 503).
	Status  string       `json:"status"`
	Storage ReadyStorage `json:"storage"`
}

// ReadyStorage is the storage part of a ReadyResponse.
type ReadyStorage struct {
	Readable bool `json:"readable"`
	Writable bool `json:"writable"`
	// AcceptingPublishes is Readable, Writable and at least MinFreeBytes
	// free.
	AcceptingPublishes bool `json:"accepting_publishes"`
	// FreeBytes and TotalBytes are omitted where they can't be measured.
	FreeBytes    *uint64 `json:"free_bytes,omitempty"`
	TotalBytes   *uint64 `json:"total_bytes,omitempty"`
	MinFreeBytes uint64  `json:"min_free_bytes"`
}

// handleReady is the readiness probe. Its status code answers one question:
// can this registry serve reads? That is 200 for as long as the storage
// directory can be read — including while the volume is full or read-only,
// when publishes are refused but every pack is still there to be fetched;
// taking the only replica out of service then would turn a publish outage
// into a total one. Whether publishes are accepted is in the body (and in
// the mockly_registry_storage_* metrics), for people and alerts.
func (s *Server) handleReady(w http.ResponseWriter, _ *http.Request) {
	st := s.storageStatus()
	resp := ReadyResponse{Status: "ready", Storage: ReadyStorage{
		Readable:           st.readErr == nil,
		Writable:           st.writeErr == nil,
		AcceptingPublishes: st.acceptsPublishes(),
		MinFreeBytes:       s.cfg.minFreeBytes(),
	}}
	if st.spaceKnown {
		resp.Storage.FreeBytes, resp.Storage.TotalBytes = &st.free, &st.total
	}
	status := http.StatusOK
	switch {
	case st.readErr != nil:
		resp.Status, status = "unavailable", http.StatusServiceUnavailable
		s.log.Error("storage is not readable", "storage", s.cfg.Storage, "err", st.readErr)
	case !st.acceptsPublishes():
		resp.Status = "degraded"
	}
	writeJSON(w, status, resp)
}

// ── request instrumentation ─────────────────────────────────────────────

// probeRoutes are logged at debug level so probes and scrapes don't flood
// the log.
var probeRoutes = map[string]bool{"/healthz": true, "/readyz": true, "/metrics": true}

// knownMethods bounds the method label: anything else is "other", so a
// client can't mint metric series with made-up methods.
var knownMethods = map[string]bool{
	http.MethodGet: true, http.MethodHead: true, http.MethodPut: true, http.MethodPost: true,
	http.MethodDelete: true, http.MethodPatch: true, http.MethodOptions: true,
}

// errTooSlow is returned by a response write (or an upload read) cut off for
// running below the minimum transfer rate.
var errTooSlow = errors.New("transfer below the minimum rate")

// statusWriter records the status and size of a response, and holds the
// client to the transfer rules while it is being written: every write gets
// a fresh deadline (so a client that stops reading is cut off after the
// idle timeout instead of holding the response, its buffers and its file
// descriptors for as long as it likes), and a client that does keep reading,
// but slower than the minimum rate, is cut off too.
type statusWriter struct {
	http.ResponseWriter
	rc     *http.ResponseController
	rules  timings
	status int
	bytes  int64
	// abort is why the response was cut off ("" if it wasn't): "idle" or
	// "slow".
	abort string

	// waited and moved are the time spent inside writes that had to wait
	// for the client, and the bytes written, in the current rate window.
	waited time.Duration
	moved  int64
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.abort != "" {
		return 0, errTooSlow
	}
	start := time.Now()
	_ = w.rc.SetWriteDeadline(start.Add(w.rules.idle))
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	if err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			w.abort = "idle"
		}
		return n, err
	}
	// Writes the kernel takes at once say nothing about the client; only
	// time spent blocked on it counts towards the rate.
	if w.rules.minRate <= 0 {
		return n, nil
	}
	w.moved += int64(n)
	if took := time.Since(start); took >= time.Millisecond {
		w.waited += took
	}
	if w.waited >= w.rules.rateWindow {
		if float64(w.moved) < float64(w.rules.minRate)*w.waited.Seconds() {
			w.abort = "slow"
			// Whatever net/http still tries to flush fails at once.
			_ = w.rc.SetWriteDeadline(time.Unix(1, 0))
			return n, errTooSlow
		}
		w.waited, w.moved = 0, 0
	}
	return n, nil
}

// Unwrap lets http.ResponseController reach the connection's deadlines.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// headerRecorder captures what a handler would have answered without
// sending it.
type headerRecorder struct {
	header http.Header
	status int
}

func (h *headerRecorder) Header() http.Header { return h.header }
func (h *headerRecorder) WriteHeader(status int) {
	if h.status == 0 {
		h.status = status
	}
}
func (h *headerRecorder) Write(p []byte) (int, error) { return len(p), nil }

// instrument wraps the API: it authenticates the request once (handlers read
// the result with requestToken), answers requests no route matches in the
// API's own JSON error shape instead of net/http's text/plain, applies the
// response rules (see statusWriter) and the headers every response carries,
// and records the access log line and the request metrics.
func (s *Server) instrument(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rc := http.NewResponseController(w)
		// A keep-alive connection still carries the write deadline of its
		// previous response; nothing of this one has been written yet.
		_ = rc.SetWriteDeadline(time.Time{})
		if r.ContentLength != 0 {
			// A request body is only ever read by a publish, which sets its
			// own deadlines as it reads. Any other body — and the body of a
			// publish refused before reading it — is something net/http
			// drains after the handler; without a deadline a client could
			// hold the connection open by trickling it.
			_ = rc.SetReadDeadline(start.Add(s.rules.bodyWait))
		}
		sw := &statusWriter{ResponseWriter: w, rc: rc, rules: s.rules}
		// Nothing served here is meant to be interpreted by a browser as
		// anything but what its Content-Type says.
		sw.Header().Set("X-Content-Type-Options", "nosniff")
		auth := s.authenticate(r)
		r = r.WithContext(context.WithValue(r.Context(), tokenKey{}, auth))

		route := "unmatched"
		if len(r.RequestURI) > maxRequestTarget {
			// Before anything parses or matches it.
			route = "too_long"
			writeError(sw, http.StatusRequestURITooLong, fmt.Sprintf("the request target is over %d bytes", maxRequestTarget))
		} else if h, pattern := mux.Handler(r); pattern == "" {
			// No route: net/http's own 404, or 405 with an Allow header.
			rec := &headerRecorder{header: http.Header{}}
			h.ServeHTTP(rec, r)
			if allow := rec.header.Get("Allow"); allow != "" {
				sw.Header().Set("Allow", allow)
			}
			if rec.status == http.StatusMethodNotAllowed {
				writeError(sw, rec.status, "method not allowed")
			} else {
				writeError(sw, http.StatusNotFound, "not found")
			}
		} else {
			mux.ServeHTTP(sw, r)
			if _, path, ok := strings.Cut(r.Pattern, " "); ok {
				route = path
			}
		}

		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		elapsed := time.Since(start)
		method := r.Method
		if !knownMethods[method] {
			method = "other"
		}
		status := strconv.Itoa(sw.status)
		s.metrics.requests.WithLabelValues(method, route, status).Inc()
		s.metrics.duration.WithLabelValues(method, route, status).Observe(elapsed.Seconds())
		if sw.abort != "" {
			s.metrics.aborted.WithLabelValues("download", sw.abort).Inc()
			resetOnClose(r.Context())
		}

		level := slog.LevelInfo
		if probeRoutes[route] {
			level = slog.LevelDebug
		}
		path := r.URL.Path
		if len(path) > 512 {
			path = path[:512] + "…"
		}
		attrs := []slog.Attr{
			slog.String("method", r.Method),
			slog.String("path", path),
			slog.Int("status", sw.status),
			slog.Int64("bytes", sw.bytes),
			// A number of milliseconds in both log formats (slog would
			// render a Duration as "5.49ms" in text and as integer
			// nanoseconds in JSON).
			slog.Float64("duration_ms", float64(elapsed.Microseconds())/1000),
			slog.String("remote", s.remoteAddr(r)),
		}
		if auth.tok != nil {
			// The token's configured name — never the token.
			attrs = append(attrs, slog.String("token", auth.tok.name))
		} else if auth.expired != nil {
			attrs = append(attrs, slog.String("token", auth.expired.name), slog.Bool("token_expired", true))
		}
		if sw.abort != "" {
			attrs = append(attrs, slog.String("aborted", sw.abort))
		}
		s.log.LogAttrs(r.Context(), level, "request", attrs...)
	})
}

// remoteAddr is the client address for the access log: the connection's
// peer, or — only with trust_proxy — the last X-Forwarded-For entry, which
// is the one the proxy directly in front of the registry appended (earlier
// entries are whatever the client claimed), if it is an IP address.
func (s *Server) remoteAddr(r *http.Request) string {
	if s.cfg.TrustProxy {
		values := r.Header.Values("X-Forwarded-For")
		if len(values) > 0 {
			parts := strings.Split(values[len(values)-1], ",")
			// Only an address is taken from the header: anything else in
			// it (a token pasted into the wrong header, log-forging text)
			// never reaches the log, and the peer is logged instead. An IPv6
			// zone ("fe80::1%eth0") is free text that parses as part of an
			// address, so an address with one is refused the same way.
			if last := strings.TrimSpace(parts[len(parts)-1]); last != "" {
				if addr, err := netip.ParseAddr(strings.Trim(last, "[]")); err == nil && addr.Zone() == "" {
					return addr.String()
				}
				if ap, err := netip.ParseAddrPort(last); err == nil && ap.Addr().Zone() == "" {
					return ap.Addr().String()
				}
			}
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
