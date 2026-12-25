package registry

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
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
	registry  *prometheus.Registry
	requests  *prometheus.CounterVec
	duration  *prometheus.HistogramVec
	publishes *prometheus.CounterVec
	pulls     *prometheus.CounterVec
	uploads   prometheus.Gauge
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
		uploads: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "mockly_registry_uploads_in_flight",
			Help: "Publish uploads currently being received.",
		}),
	}
	m.registry.MustRegister(m.requests, m.duration, m.publishes, m.pulls, m.uploads)
	return m
}

// watchReadiness exports the storage readiness probe as a gauge, evaluated
// on scrape.
func (m *metrics) watchReadiness(writable func() error) {
	m.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "mockly_registry_storage_ready",
		Help: "1 if the storage directory is writable (what /readyz reports), else 0.",
	}, func() float64 {
		if writable() != nil {
			return 0
		}
		return 1
	}))
}

// MetricsHandler serves the registry's metrics in the Prometheus text
// format. It is mounted at GET /metrics on the main listener, or on
// metrics_listen alone when that is configured.
func (s *Server) MetricsHandler() http.Handler {
	return promhttp.HandlerFor(s.metrics.registry, promhttp.HandlerOpts{})
}

// ── health ──────────────────────────────────────────────────────────────

// handleHealth is the liveness probe: the process is up and serving.
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	_, _ = io.WriteString(w, "ok\n")
}

// readyProbe remembers the last storage write probe for readyCacheFor, so
// probes (and scrapes) can't be turned into a stream of disk writes.
type readyProbe struct {
	mu  sync.Mutex
	at  time.Time
	err error
}

// storageWritable reports whether a file can be created in the storage
// directory right now (give or take readyCacheFor).
func (s *Server) storageWritable() error {
	p := &s.ready
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.at.IsZero() || time.Since(p.at) >= readyCacheFor {
		p.err = probeWritable(s.cfg.Storage)
		p.at = time.Now()
	}
	return p.err
}

// handleReady is the readiness probe: 200 only while the storage directory
// is writable, since a registry that can't store a publish (or a mirrored
// version) shouldn't receive traffic.
func (s *Server) handleReady(w http.ResponseWriter, _ *http.Request) {
	if err := s.storageWritable(); err != nil {
		s.log.Error("storage is not writable", "storage", s.cfg.Storage, "err", err)
		writeError(w, http.StatusServiceUnavailable, "storage is not writable")
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = io.WriteString(w, "ok\n")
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

// statusWriter records the status and size of a response.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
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
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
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
// API's own JSON error shape instead of net/http's text/plain, and records
// the access log line and the request metrics.
func (s *Server) instrument(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		tok := s.authenticate(r)
		r = r.WithContext(context.WithValue(r.Context(), tokenKey{}, tok))

		route := "unmatched"
		if h, pattern := mux.Handler(r); pattern == "" {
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

		level := slog.LevelInfo
		if probeRoutes[route] {
			level = slog.LevelDebug
		}
		attrs := []slog.Attr{
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", sw.status),
			slog.Int64("bytes", sw.bytes),
			slog.Duration("duration", elapsed),
			slog.String("remote", s.remoteAddr(r)),
		}
		if tok != nil {
			// The token's configured name — never the token.
			attrs = append(attrs, slog.String("token", tok.name))
		}
		s.log.LogAttrs(r.Context(), level, "request", attrs...)
	})
}

// remoteAddr is the client address for the access log: the connection's
// peer, or — only with trust_proxy — the last X-Forwarded-For entry, which
// is the one the proxy directly in front of the registry appended (earlier
// entries are whatever the client claimed).
func (s *Server) remoteAddr(r *http.Request) string {
	if s.cfg.TrustProxy {
		values := r.Header.Values("X-Forwarded-For")
		if len(values) > 0 {
			parts := strings.Split(values[len(values)-1], ",")
			if last := strings.TrimSpace(parts[len(parts)-1]); last != "" {
				return last
			}
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
