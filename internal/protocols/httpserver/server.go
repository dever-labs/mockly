// Package httpserver implements the HTTP mock server.
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
	"github.com/dever-labs/mockly/internal/streamregistry"
	"github.com/dever-labs/mockly/internal/tlsutil"
	"github.com/dever-labs/mockly/internal/webhook"
)

// Server is the HTTP mock server.
type Server struct {
	cfg       *config.HTTPConfig
	store     *state.Store
	scenarios *scenarios.Store
	log       *logger.Logger
	webhooks  *webhook.Sender
	streams   *streamregistry.Registry

	mu         sync.RWMutex
	mocks      []config.HTTPMock
	callCounts map[string]int64 // mock ID → total call count (for sequences + API)

	recorder *recorder // non-nil when HTTP record mode is enabled

	errLog io.Writer // where request-time errors are logged; os.Stderr unless SetErrorLog
}

// SetErrorLog sends the server's request-time error log (e.g. a body file
// that can't be read) to w instead of os.Stderr. Call it before Start.
func (s *Server) SetErrorLog(w io.Writer) {
	s.errLog = w
}

// logBodyError logs, at error level, that a mock's body file could not be
// read, with the full path and cause (err carries both).
func (s *Server) logBodyError(source, id string, err error) {
	w := s.errLog
	if w == nil {
		w = os.Stderr
	}
	_, _ = fmt.Fprintf(w, "error: http mock %s: %v\n", describeMock(source, id), err)
}

// bodyErrorResponse is the 500 body for a mock whose body file could not
// be read. It names the mock but never the file's path.
func bodyErrorResponse(source, id string) string {
	b, _ := json.Marshal(map[string]string{
		"error": "mockly: the body of mock " + describeMock(source, id) + " could not be read; see the server log",
	})
	return string(b)
}

// describeMock names a mock as `"id"`, or `"id" (pack <source>)` for one
// that comes from a pack.
func describeMock(source, id string) string {
	if source == "" {
		return strconv.Quote(id)
	}
	return strconv.Quote(id) + " (pack " + source + ")"
}

// New creates a Server. The mocks slice is taken from cfg initially but can
// be replaced at runtime via SetMocks. wh may be nil, in which case any
// mock-attached webhooks are silently skipped (used by tests that don't
// care about outbound callbacks).
func New(cfg *config.HTTPConfig, store *state.Store, sc *scenarios.Store, log *logger.Logger, wh *webhook.Sender) *Server {
	s := &Server{
		cfg:        cfg,
		store:      store,
		scenarios:  sc,
		log:        log,
		webhooks:   wh,
		streams:    streamregistry.New(),
		mocks:      append([]config.HTTPMock(nil), cfg.Mocks...),
		callCounts: make(map[string]int64),
	}
	if cfg.Record != nil && cfg.Record.Enabled {
		s.recorder = newRecorder(cfg.Record)
	}
	return s
}

// SetMocks replaces the current mock list and resets all call counts.
func (s *Server) SetMocks(mocks []config.HTTPMock) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mocks = append([]config.HTTPMock(nil), mocks...)
	s.callCounts = make(map[string]int64)
}

// GetMocks returns the current mock list.
func (s *Server) GetMocks() []config.HTTPMock {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]config.HTTPMock(nil), s.mocks...)
}

// CallCount returns how many times the mock with the given ID has been called.
func (s *Server) CallCount(mockID string) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.callCounts[mockID]
}

// CallCountOf is CallCount for the mock with the given id of one source (""
// for the local config, else a pack; see config.HTTPMock.Source).
func (s *Server) CallCountOf(source, mockID string) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.callCounts[callKey(source, mockID)]
}

// callKey is the key of anything kept per mock: the id alone for a local
// mock, as before packs existed, and "<source>\x00<id>" for a pack's.
func callKey(source, id string) string {
	if source == "" {
		return id
	}
	return source + "\x00" + id
}

// ResetCallCount zeroes the call counter of the mock with the given id of
// one source ("" for the local config).
func (s *Server) ResetCallCount(source, mockID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.callCounts, callKey(source, mockID))
}

// ResetCallCounts zeroes all call counters.
func (s *Server) ResetCallCounts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.callCounts = make(map[string]int64)
}

// Start begins listening. It blocks until ctx is cancelled.
// httpListener is a single bound listener: the default one (name "")
// configured via HTTPConfig.Port/TLS, or one of HTTPConfig.Listeners.
type httpListener struct {
	name string // "" = default listener
	port int
	tls  *config.TLSConfig
}

// listenerCtxKey is the context key under which the originating listener's
// name is stored on each request, so handleRequest can restrict matching to
// mocks assigned to that listener (see Server.mocksForListener).
type listenerCtxKey struct{}

// Start begins listening on the default listener (cfg.Port/cfg.TLS) and any
// additional listeners configured via cfg.Listeners. It blocks until ctx is
// cancelled, at which point every listener is shut down gracefully.
func (s *Server) Start(ctx context.Context) error {
	listeners := make([]httpListener, 0, 1+len(s.cfg.Listeners))
	listeners = append(listeners, httpListener{name: "", port: s.cfg.Port, tls: s.cfg.TLS})
	for _, l := range s.cfg.Listeners {
		listeners = append(listeners, httpListener{name: l.Name, port: l.Port, tls: l.TLS})
	}

	servers := make([]*http.Server, 0, len(listeners))
	lns := make([]net.Listener, 0, len(listeners))
	// closeOpened closes every listener bound so far, used both when setup
	// fails partway through (lines below) and when one already-serving
	// listener errors out while others are still running (see errCh case).
	closeOpened := func() {
		for _, ln := range lns {
			_ = ln.Close()
		}
	}
	for _, l := range listeners {
		r := chi.NewRouter()
		r.Use(middleware.Recoverer)
		r.Use(noSniffMiddleware)
		r.HandleFunc("/*", s.handlerFor(l.name))

		addr := fmt.Sprintf(":%d", l.port)
		srv := &http.Server{Addr: addr, Handler: r, ReadHeaderTimeout: 5 * time.Second}

		ln, err := net.Listen("tcp", addr)
		if err != nil {
			closeOpened()
			return fmt.Errorf("http mock server listen %s (listener %s): %w", addr, listenerLabel(l.name), err)
		}
		ln, err = tlsutil.WrapListener(ln, l.tls)
		if err != nil {
			_ = ln.Close()
			closeOpened()
			return fmt.Errorf("http mock server tls (listener %s): %w", listenerLabel(l.name), err)
		}

		servers = append(servers, srv)
		lns = append(lns, ln)
	}

	errCh := make(chan error, len(servers))
	for i := range servers {
		srv, ln := servers[i], lns[i]
		go func() { errCh <- srv.Serve(ln) }()
	}

	shutdownAll := func() error {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var firstErr error
		for _, srv := range servers {
			if err := srv.Shutdown(shutCtx); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	}

	select {
	case <-ctx.Done():
		return shutdownAll()
	case err := <-errCh:
		// One listener's Serve returned (e.g. a non-shutdown accept error)
		// before ctx was cancelled: stop every other listener too instead
		// of leaving them bound and their Serve goroutines running.
		_ = shutdownAll()
		return err
	}
}

// listenerLabel renders a listener name for error messages: the default
// listener (name "") is labeled "default" instead of an empty string.
func listenerLabel(name string) string {
	if name == "" {
		return "default"
	}
	return fmt.Sprintf("%q", name)
}

// handlerFor returns an http.HandlerFunc bound to the named listener (""
// for the default listener), tagging each request's context so
// handleRequest only matches mocks assigned to that listener.
func (s *Server) handlerFor(listenerName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), listenerCtxKey{}, listenerName))
		s.handleRequest(w, r)
	}
}

// noSniffMiddleware sets X-Content-Type-Options: nosniff on every response,
// on every listener. Mock responses may reflect request-derived data
// verbatim when their declared Content-Type is not HTML (JSON/plain/binary
// mocks intentionally echo input unescaped — see engine.RenderHTML vs.
// engine.Render), which is safe as long as a browser renders the response
// strictly as the declared Content-Type. Without this header, MIME-sniffing
// could still promote an ambiguous/unknown-typed response (e.g. one with no
// or a generic Content-Type) into being parsed as HTML, defeating that
// content-type-based safety assumption. This closes that gap for every
// response written through w — except truncateResponse's hijacked-connection
// branch, which bypasses w.Header() entirely and sets its own nosniff header
// directly (see truncateResponse).
func noSniffMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}

// isScriptableXML reports whether a response of this Content-Type is an XML
// document a browser renders and runs script in: SVG, and generic XML (which
// may hold XHTML-namespaced elements). Those are templated with the plain,
// non-escaping engine — XML and SOAP mocks echo request data, XML included,
// on purpose — so request-derived data in them is not escaped. HTML and
// XHTML are not included: they are escaped (engine.RenderHTML), and an HTML
// mock's own scripts are meant to run.
//
// A malformed Content-Type is judged by its media type all the same:
// browsers ignore a parameter they can't parse (ParseMediaType still returns
// the type, with ErrInvalidMediaParameter). Anything else that doesn't parse
// is split the way a browser splits it — into comma-separated values, each
// typed by what precedes its first ";" — and is scriptable if any value is.
func isScriptableXML(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	if err == nil || errors.Is(err, mime.ErrInvalidMediaParameter) {
		return scriptableXMLType(mt)
	}
	for _, value := range strings.Split(contentType, ",") {
		mt, _, _ := strings.Cut(value, ";")
		if scriptableXMLType(mt) {
			return true
		}
	}
	return false
}

// scriptableXMLType is isScriptableXML for a bare media type.
func scriptableXMLType(mt string) bool {
	mt = strings.ToLower(strings.TrimSpace(mt))
	if mt == "application/xhtml+xml" {
		return false
	}
	return mt == "text/xml" || mt == "application/xml" || strings.HasSuffix(mt, "+xml")
}

// sandboxScriptableXML sets "Content-Security-Policy: sandbox" on a response
// that isScriptableXML, unless the mock declared a policy of its own: a
// browser then renders the document with scripts disabled, so request data
// echoed into it unescaped can't run as script (reflected XSS). Clients
// other than browsers ignore the header.
func sandboxScriptableXML(h http.Header) {
	if h.Get("Content-Security-Policy") == "" && isScriptableXML(h.Get("Content-Type")) {
		h.Set("Content-Security-Policy", "sandbox")
	}
}

// headerSet reports whether headers has name, in any letter case.
func headerSet(headers map[string]string, name string) bool {
	for k := range headers {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// mocksForListener filters mocks down to the ones reachable on listenerName:
// mocks with no Listener set stay on the default listener (listenerName ""),
// mocks with Listener set only match requests that arrived on that same
// named listener.
func mocksForListener(mocks []config.HTTPMock, listenerName string) []config.HTTPMock {
	if listenerName == "" {
		allDefault := true
		for i := range mocks {
			if mocks[i].Listener != "" {
				allDefault = false
				break
			}
		}
		if allDefault {
			return mocks
		}
	}
	filtered := make([]config.HTTPMock, 0, len(mocks))
	for i := range mocks {
		if mocks[i].Listener == listenerName {
			filtered = append(filtered, mocks[i])
		}
	}
	return filtered
}

func (s *Server) handleRequest(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	bodyReader := io.Reader(r.Body)
	if s.cfg.MaxBodyBytes > 0 {
		bodyReader = io.LimitReader(r.Body, s.cfg.MaxBodyBytes)
	}
	body, err := io.ReadAll(bodyReader)
	defer r.Body.Close() //nolint:errcheck
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	hdrs := make(map[string]string, len(r.Header))
	for k, v := range r.Header {
		hdrs[k] = strings.Join(v, ", ")
	}

	queryValues := r.URL.Query()
	querySingle := make(map[string]string, len(queryValues))
	for k, v := range queryValues {
		if len(v) > 0 {
			querySingle[k] = v[0]
		}
	}

	// Protocol fault: inject latency before processing, and rate limiting
	// short-circuits everything else, simulating a throttled API returning
	// e.g. 429 once the configured requests-per-second is exceeded.
	fault := s.scenarios.EffectiveHTTPFault()
	if fault != nil && fault.RateLimit != nil &&
		s.scenarios.RateLimited("http:global", fault.RateLimit.RequestsPerSecond) {
		s.respondRateLimited(w, r, hdrs, string(body), start, fault.RateLimit)
		return
	}
	if fault != nil {
		if d := s.scenarios.ResolveDelay(fault.Delay.Duration, fault.DelayRange); d > 0 {
			time.Sleep(d)
		}
	}

	s.mu.RLock()
	mocks := s.mocks
	s.mu.RUnlock()
	listenerName, _ := r.Context().Value(listenerCtxKey{}).(string)
	mocks = mocksForListener(mocks, listenerName)

	// NTLM pre-flight: if any mock for this path/method requires NTLM auth,
	// handle the 3-step handshake before normal matching.
	if handled := s.handleNTLM(w, r, mocks, hdrs); handled {
		return
	}

	result, matched := engine.HTTPMatch(mocks, r.Method, r.URL.Path, queryValues, hdrs, string(body), s.store)

	// Record mode: an unmatched request is transparently proxied to the
	// real upstream and captured as a new mock, so every subsequent
	// identical request is replayed locally instead of reaching Target
	// again. Falls through to the normal "no mock matched" response if the
	// upstream can't be reached.
	if !matched && s.recorder != nil {
		if s.recordAndServe(w, r, listenerName, hdrs, querySingle, body, start) {
			return
		}
	}

	status := http.StatusNotFound
	respBody := `{"error":"no mock matched"}`
	respHdrs := map[string]string{"Content-Type": "application/json"}
	matchedID, matchedSource := "", ""
	delay := time.Duration(0)
	var stream *config.HTTPStream
	var reqCtx engine.RequestContext
	var bodyErr error // the chosen body's file could not be read

	// Opt-in near-miss diagnostics: only computed (and only changes the
	// response) when explicitly requested, so normal 404 behavior for real
	// client integrations is unchanged.
	var nearMisses []engine.NearMiss
	if !matched && debugRequested(r) {
		nearMisses = engine.HTTPDiagnose(mocks, r.Method, r.URL.Path, queryValues, hdrs, string(body), s.store)
		if len(nearMisses) > 0 {
			if b, err := json.Marshal(map[string]interface{}{
				"error":       "no mock matched",
				"near_misses": nearMisses,
			}); err == nil {
				respBody = string(b)
			}
		}
	}

	if matched {
		status = result.Status
		respBody = result.Body
		respHdrs = result.Headers
		matchedID, matchedSource = result.MockID, result.Source
		delay = result.Delay
		stream = result.Stream
		bodyErr = result.BodyErr

		reqCtx = engine.RequestContext{
			Method:     r.Method,
			Path:       r.URL.Path,
			Query:      querySingle,
			Headers:    hdrs,
			Body:       string(body),
			PathParams: result.PathParams,
			Namespace:  result.Source,
		}

		// Increment call counter and select sequence response if configured.
		// Counters are kept per source and id: two sources may use the same
		// id (ids are only unique within a source).
		countKey := callKey(result.Source, matchedID)
		s.mu.Lock()
		s.callCounts[countKey]++
		callN := s.callCounts[countKey] // 1-based
		s.mu.Unlock()

		// The matched mock, for sequence + per-mock fault: the very mock
		// HTTPMatch matched, not the first one with its id.
		var matchedMock *config.HTTPMock
		if result.Index >= 0 && result.Index < len(mocks) {
			matchedMock = &mocks[result.Index]
		}

		// Fire any outbound webhooks configured on this mock. Dispatch is
		// asynchronous and never blocks or affects the HTTP response below.
		if matchedMock != nil && s.webhooks != nil {
			for _, wh := range matchedMock.Webhooks {
				s.webhooks.Dispatch("http", matchedMock.ID, wh, reqCtx)
			}
		}

		if matchedMock != nil && len(matchedMock.Sequence) > 0 {
			stream = nil
			idx := int(callN) - 1 // 0-based
			seq := matchedMock.Sequence
			switch {
			case idx < len(seq):
				entry := seq[idx]
				if entry.Status != 0 {
					status = entry.Status
				}
				if !entry.Body.IsEmpty() {
					var bodyCT string
					respBody, bodyCT, bodyErr = engine.RenderHTTPBody(entry.Body, reqCtx, entry.Headers["Content-Type"])
					if bodyCT != "" && respHdrs["Content-Type"] == "" {
						respHdrs["Content-Type"] = bodyCT
					}
				}
				for k, v := range entry.Headers {
					respHdrs[k] = engine.Render(v, reqCtx)
				}
				if entry.Delay.Duration > 0 {
					delay = entry.Delay.Duration
				}
			default:
				exhausted := matchedMock.SequenceExhausted
				if exhausted == "" {
					exhausted = config.SequenceExhaustedHoldLast
				}
				switch exhausted {
				case config.SequenceExhaustedLoop:
					loopIdx := (idx) % len(seq)
					entry := seq[loopIdx]
					if entry.Status != 0 {
						status = entry.Status
					}
					if !entry.Body.IsEmpty() {
						var bodyCT string
						respBody, bodyCT, bodyErr = engine.RenderHTTPBody(entry.Body, reqCtx, entry.Headers["Content-Type"])
						if bodyCT != "" && respHdrs["Content-Type"] == "" {
							respHdrs["Content-Type"] = bodyCT
						}
					}
					for k, v := range entry.Headers {
						respHdrs[k] = engine.Render(v, reqCtx)
					}
					if entry.Delay.Duration > 0 {
						delay = entry.Delay.Duration
					}
				case config.SequenceExhaustedNotFound:
					status = http.StatusNotFound
					respBody = `{"error":"sequence exhausted"}`
					bodyErr = nil // the mock's own body is not used
				default: // hold_last
					entry := seq[len(seq)-1]
					if entry.Status != 0 {
						status = entry.Status
					}
					if !entry.Body.IsEmpty() {
						var bodyCT string
						respBody, bodyCT, bodyErr = engine.RenderHTTPBody(entry.Body, reqCtx, entry.Headers["Content-Type"])
						if bodyCT != "" && respHdrs["Content-Type"] == "" {
							respHdrs["Content-Type"] = bodyCT
						}
					}
					for k, v := range entry.Headers {
						respHdrs[k] = engine.Render(v, reqCtx)
					}
					if entry.Delay.Duration > 0 {
						delay = entry.Delay.Duration
					}
				}
			}
		}

		// Apply the first active scenario patch for this mock (if any).
		if patch := s.scenarios.PatchFor(result.Source, matchedID); patch != nil {
			stream = nil
			if patch.Disabled {
				status = http.StatusNotFound
				respBody = `{"error":"mock disabled by active scenario"}`
				matchedID, matchedSource = "", ""
				delay = 0
				bodyErr = nil // no body of the mock's is used
			} else {
				if patch.Status != 0 {
					status = patch.Status
				}
				for k, v := range patch.Headers {
					respHdrs[k] = engine.Render(v, reqCtx)
				}
				if patch.Body != "" {
					bodyErr = nil // the patch's body replaces the unreadable one
					// Render with the same Content-Type-aware escaping used
					// everywhere else a body is produced (engine.RenderHTTPBody).
					// Applied after patch.Headers above so a patch that overrides
					// both Content-Type and Body in the same patch is judged by
					// its own new Content-Type, not the mock's original one. A
					// scenario patch can override a text/html mock's body with
					// request-derived templated data, and the plain (non-escaping)
					// Render would reflect it unescaped — reopening the exact
					// reflected-XSS class this fix closes elsewhere.
					if engine.IsHTMLContentType(respHdrs["Content-Type"]) {
						respBody = engine.RenderHTML(patch.Body, reqCtx)
					} else {
						respBody = engine.Render(patch.Body, reqCtx)
					}
				}
				if patch.Delay != nil {
					delay = patch.Delay.Duration
				}
			}
		}

		// A body file that can't be read is the server's fault, not the
		// mock's content: answer a 500 that names the mock but not the
		// file's path on this host, and log the path and error for the
		// operator. A stream's events are its body, so it is unaffected.
		// Judged after the sequence and the scenario patch, so only a body
		// that is actually sent counts: a sequence entry, an exhausted
		// sequence's 404 or a patch that replaces the body (or disables the
		// mock) is answered as configured.
		if bodyErr != nil && stream == nil {
			s.logBodyError(result.Source, result.MockID, bodyErr)
			status = http.StatusInternalServerError
			respBody = bodyErrorResponse(result.Source, result.MockID)
			respHdrs = map[string]string{"Content-Type": "application/json"}
		}

		// Per-mock fault (applied after scenario patches).
		if matchedMock != nil && matchedMock.Fault != nil {
			mf := matchedMock.Fault
			delay += s.scenarios.ResolveDelay(mf.Delay.Duration, mf.DelayRange)
			switch {
			case mf.RateLimit != nil && s.scenarios.RateLimited("http:mock:"+callKey(matchedMock.Source, matchedMock.ID), mf.RateLimit.RequestsPerSecond):
				stream = nil
				status = mf.RateLimit.OverLimitStatus
				if status == 0 {
					status = http.StatusTooManyRequests
				}
				if mf.RateLimit.Body != "" {
					respBody = mf.RateLimit.Body
				} else {
					respBody = `{"error":"rate limit exceeded"}`
				}
			case mf.StatusOverride != 0 && s.scenarios.ShouldFault(mf.ErrorRate):
				stream = nil
				status = mf.StatusOverride
				if mf.Body != "" {
					respBody = mf.Body
				}
				for k, v := range mf.Headers {
					respHdrs[k] = v
				}
			}
		}
	}

	// Protocol fault: probabilistically override status/body/headers.
	// Only fires if status or body is explicitly set — a delay-only fault
	// injects latency without altering the response.
	// The default error body is only added for error status codes (≥ 400);
	// 1xx/2xx/3xx faults (e.g. redirects) leave the response body unchanged
	// unless an explicit body is provided.
	faultFires := fault != nil && s.scenarios.RollFault(fault.ErrorRate) &&
		(fault.Abort || fault.TruncateBody > 0 || fault.Status != 0 || fault.Body != "")

	if faultFires && !fault.Abort {
		stream = nil
		// Apply status/body/header overrides regardless of truncate; truncate uses them.
		if fault.Status != 0 || fault.Body != "" {
			status = fault.Status
			if status == 0 {
				status = http.StatusServiceUnavailable
			}
			if fault.Body != "" {
				respBody = fault.Body
			} else if status >= 400 {
				respBody = `{"error":"fault injected"}`
			}
		}
		for k, v := range fault.Headers {
			respHdrs[k] = v
		}
	}

	if delay > 0 {
		time.Sleep(delay)
	}

	// Connection-level faults: evaluated after delay, before writing response.
	if faultFires && fault.Abort {
		abortConn(w)
		return
	}
	if faultFires && fault.TruncateBody > 0 {
		truncateResponse(w, status, respHdrs, respBody, fault.TruncateBody)
		return
	}

	for k, v := range respHdrs {
		w.Header().Set(k, v)
	}
	if w.Header().Get("Content-Type") == "" {
		// Guard against reflected XSS: mock responses (streamed or not) may
		// echo request-derived data via templating, so default to a
		// non-renderable content type whenever the mock didn't specify one
		// (mirrors truncateResponse's existing Content-Type default). This
		// is defense-in-depth alongside the X-Content-Type-Options: nosniff
		// header set for every response (see noSniffMiddleware).
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	sandboxScriptableXML(w.Header())
	w.WriteHeader(status)

	if stream != nil && len(stream.Events) > 0 {
		s.writeStream(w, r, w.Header().Get("Content-Type"), stream, reqCtx, matchedSource, matchedID)
	} else {
		_, _ = fmt.Fprint(w, respBody)
	}

	s.log.Log(logger.Entry{
		Protocol:      "http",
		Method:        r.Method,
		Path:          r.URL.Path,
		Status:        status,
		Duration:      time.Since(start).Milliseconds(),
		Headers:       hdrs,
		Body:          string(body),
		MatchedID:     matchedID,
		MatchedSource: matchedSource,
		PathParams:    result.PathParams,
		NearMisses:    toLoggerNearMisses(nearMisses),
	})
}

// recordAndServe proxies r to the recorder's Target, writes the real
// response back to w, and captures it as a new mock appended to s.mocks so
// subsequent identical requests are replayed without reaching Target again.
// listenerName is the listener r arrived on ("" for the default listener);
// it's stamped onto the captured mock so replay stays scoped to that same
// listener (see recorder.capture).
// Returns false (writing nothing) if the upstream couldn't be reached, so
// the caller can fall back to the normal "no mock matched" response.
func (s *Server) recordAndServe(w http.ResponseWriter, r *http.Request, listenerName string, hdrs map[string]string, query map[string]string, body []byte, start time.Time) bool {
	status, respHdrs, respBody, err := s.recorder.forward(r, body)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warn: %v\n", err)
		return false
	}

	mock := s.recorder.capture(listenerName, r.Method, r.URL.Path, query, status, respHdrs, respBody)

	s.mu.Lock()
	// A concurrent request for the same not-yet-recorded endpoint may have
	// already been proxied and appended its own mock while we were waiting
	// on the upstream response above; skip appending a duplicate in that
	// case so the recorded set (and save_to file) stays de-duplicated.
	if !s.hasEquivalentMockLocked(mock.Listener, mock.Request) {
		// A recorded mock is a local one: it goes after the other local
		// mocks and before the packs' (the order of a merged config).
		at := len(s.mocks)
		for i := range s.mocks {
			if s.mocks[i].Source != "" {
				at = i
				break
			}
		}
		mocks := make([]config.HTTPMock, 0, len(s.mocks)+1)
		mocks = append(append(append(mocks, s.mocks[:at]...), mock), s.mocks[at:]...)
		s.mocks = mocks
	}
	s.mu.Unlock()

	for k, v := range respHdrs {
		w.Header().Set(k, v)
	}
	// Same default-guard as handleRequest's main path and truncateResponse:
	// if the proxied upstream response didn't declare a Content-Type, don't
	// let Go's net/http server auto-sniff the body and potentially promote
	// it to text/html on write.
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	sandboxScriptableXML(w.Header())
	w.WriteHeader(status)
	_, _ = w.Write(respBody)

	s.log.Log(logger.Entry{
		Protocol:      "http",
		Method:        r.Method,
		Path:          r.URL.Path,
		Status:        status,
		Duration:      time.Since(start).Milliseconds(),
		Headers:       hdrs,
		Body:          string(body),
		MatchedID:     mock.ID,
		MatchedSource: mock.Source,
	})
	return true
}

// hasEquivalentMockLocked reports whether s.mocks already contains a mock on
// the same listener with the same method/path/query as req. Used by
// recordAndServe to avoid appending a duplicate when a concurrent request
// for the same endpoint (or a mock added via the Management API while the
// proxy call was in flight) got there first. Must be called with s.mu held.
func (s *Server) hasEquivalentMockLocked(listener string, req config.HTTPRequest) bool {
	for _, m := range s.mocks {
		if m.Listener == listener && m.Request.Method == req.Method && m.Request.PathPrefix == req.PathPrefix && m.Request.Path == req.Path && queryEqual(m.Request.Query, req.Query) {
			return true
		}
	}
	return false
}

// handleNTLM intercepts requests for mocks that require NTLM authentication and
// drives the 3-step handshake. It returns true when it has written a response
// (steps 1 and 2), meaning the caller should not process the request further.
// On step 3 (type-3 Authenticate token) it returns false so normal matching proceeds.
//
// Step 1 — no NTLM token present:
//
//	→ 401 Unauthorized + WWW-Authenticate: NTLM
//
// Step 2 — NTLM type-1 (Negotiate) token present:
//
//	→ 401 Unauthorized + WWW-Authenticate: NTLM <type2-challenge>
//
// Step 3 — NTLM type-3 (Authenticate) token present:
//
//	→ returns false; normal HTTPMatch runs and the mock is served.
func (s *Server) handleNTLM(w http.ResponseWriter, r *http.Request, mocks []config.HTTPMock, hdrs map[string]string) bool {
	// Check whether any mock on this path+method requires NTLM auth.
	requiresNTLM := false
	for i := range mocks {
		m := &mocks[i]
		if m.Request.Auth == nil || !strings.EqualFold(m.Request.Auth.Type, "ntlm") {
			continue
		}
		// Only activate NTLM handling when the path/method could match.
		pathOK, _ := engine.MatchRequestPath(m.Request.PathPrefix, m.Request.Path, m.Request.PathRegex, r.URL.Path)
		methodOK := m.Request.Method == "" || m.Request.Method == "*" ||
			strings.EqualFold(m.Request.Method, r.Method)
		if pathOK && methodOK {
			requiresNTLM = true
			break
		}
	}
	if !requiresNTLM {
		return false
	}

	authHdr := hdrs["Authorization"]
	if authHdr == "" {
		authHdr = hdrs["authorization"]
	}

	// Only intercept when the client is performing NTLM (no auth, or an NTLM
	// token). If the client sends a different scheme (Bearer, Basic, API key),
	// return false so the normal mock-matching pipeline can handle it — the
	// NTLM mock will simply not match via matchAuth.
	if authHdr != "" && !strings.HasPrefix(authHdr, "NTLM ") {
		return false
	}

	tokenType := NTLMTokenType(authHdr)
	switch tokenType {
	case 1:
		// Type-1 Negotiate: respond with a type-2 Challenge.
		w.Header().Set("WWW-Authenticate", "NTLM "+ntlmChallengeToken())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, `{"error":"NTLM negotiation in progress"}`)
		return true
	case 3:
		// Type-3 Authenticate: let normal matching proceed.
		return false
	default:
		// No token or unrecognised: initiate handshake.
		w.Header().Set("WWW-Authenticate", "NTLM")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, `{"error":"NTLM authentication required"}`)
		return true
	}
}

// StatusInfo returns JSON-serialisable info about this server.
func (s *Server) StatusInfo() map[string]interface{} {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tlsEnabled := s.cfg.TLS != nil && s.cfg.TLS.Enabled
	info := map[string]interface{}{
		"protocol": "http",
		"enabled":  s.cfg.Enabled,
		"port":     s.cfg.Port,
		"tls":      tlsEnabled,
		"mocks":    len(s.mocks),
	}
	if len(s.cfg.Listeners) > 0 {
		listeners := make([]map[string]interface{}, len(s.cfg.Listeners))
		for i, l := range s.cfg.Listeners {
			listeners[i] = map[string]interface{}{
				"name": l.Name,
				"port": l.Port,
				"tls":  l.TLS != nil && l.TLS.Enabled,
			}
		}
		info["listeners"] = listeners
	}
	return info
}

// MarshalMocks returns the mock list as JSON bytes.
func (s *Server) MarshalMocks() ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return json.Marshal(s.mocks)
}

// debugRequested reports whether the request opted into near-miss match
// diagnostics via "?debug=true" or an "X-Mockly-Debug: true" header.
func debugRequested(r *http.Request) bool {
	if r.URL.Query().Get("debug") == "true" {
		return true
	}
	return strings.EqualFold(r.Header.Get("X-Mockly-Debug"), "true")
}

// toLoggerNearMisses converts engine near-miss diagnostics to the logger
// package's own (dependency-free) NearMiss type for inclusion in log entries.
func toLoggerNearMisses(in []engine.NearMiss) []logger.NearMiss {
	if len(in) == 0 {
		return nil
	}
	out := make([]logger.NearMiss, len(in))
	for i, nm := range in {
		out[i] = logger.NearMiss{MockID: nm.MockID, Reason: nm.Reason}
	}
	return out
}

// respondRateLimited writes the configured over-limit response (default 429)
// for a rate_limit fault and logs the request. Used when a global (direct or
// scenario) HTTP fault's requests_per_second has been exceeded.
func (s *Server) respondRateLimited(w http.ResponseWriter, r *http.Request, hdrs map[string]string, body string, start time.Time, rl *config.RateLimitFault) {
	status := rl.OverLimitStatus
	if status == 0 {
		status = http.StatusTooManyRequests
	}
	respBody := rl.Body
	if respBody == "" {
		respBody = `{"error":"rate limit exceeded"}`
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprint(w, respBody)

	s.log.Log(logger.Entry{
		Protocol: "http",
		Method:   r.Method,
		Path:     r.URL.Path,
		Status:   status,
		Duration: time.Since(start).Milliseconds(),
		Headers:  hdrs,
		Body:     body,
	})
}

// abortConn hijacks the connection and performs a TCP reset (RST) — the client
// receives a connection-reset error with no HTTP response.
func abortConn(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetLinger(0) // triggers RST on close instead of FIN
	}
	_ = conn.Close()
}

// sanitizeHeaderLine strips CR/LF bytes from s. The hijacked branch of
// truncateResponse hand-frames a raw HTTP/1.1 response and writes header
// lines directly to the socket, bypassing net/http's own header writer
// (which neutralizes embedded "\r"/"\n" in header values to prevent
// response splitting). Header values here can originate from mock config,
// scenario patches, or templated/request-derived data, so the same
// neutralization must be applied by hand before writing.
func sanitizeHeaderLine(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}

// truncateResponse writes the response status and headers then sends only the
// first n bytes of body before abruptly closing the connection, simulating a
// mid-transfer server crash (client gets unexpected EOF). The hijacked
// (raw-socket) branch preserves the response's actual Content-Type — it
// previously always reported "application/json" regardless of what the
// mock/fault declared.
func truncateResponse(w http.ResponseWriter, status int, headers map[string]string, body string, n int) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		// Fallback: just write normally when hijacking is unavailable.
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		// Ensure Content-Type is always set so browsers cannot sniff the body
		// as HTML and execute embedded scripts (reflected XSS).
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		sandboxScriptableXML(w.Header())
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	truncated := body
	if n < len(truncated) {
		truncated = truncated[:n]
	}
	// Preserve whatever Content-Type the mock/fault actually declared instead
	// of silently reporting a different one, defaulting the same way as the
	// non-hijack branch above (and handleRequest's own guard) when unset.
	contentType := headers["Content-Type"]
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	contentType = sanitizeHeaderLine(contentType)
	// Write raw HTTP/1.1 response with an inflated Content-Length so the client
	// expects more data than it will receive.
	claimedLen := len(body) + 128
	_, _ = fmt.Fprintf(buf, "HTTP/1.1 %d %s\r\n", status, http.StatusText(status))
	for k, v := range headers {
		// Content-Type, X-Content-Type-Options, and Content-Length are always
		// written by the hardcoded trailer line below; skip any
		// caller-supplied values for them here so the raw response never
		// ends up with duplicate header lines (undefined/inconsistent client
		// behavior for duplicated headers — including a Content-Length
		// desync/smuggling risk for any proxy sitting in front of the
		// client — and it would silently fail to let a fault's headers
		// actually override them). Transfer-Encoding is dropped outright:
		// the body written here is always raw (never actually
		// chunk-encoded), and a response carrying both Transfer-Encoding
		// and Content-Length is itself a request/response-smuggling vector
		// per RFC 7230 §3.3.3 (intermediaries may disagree on which one
		// delimits the message).
		if strings.EqualFold(k, "Content-Type") || strings.EqualFold(k, "X-Content-Type-Options") || strings.EqualFold(k, "Content-Length") || strings.EqualFold(k, "Transfer-Encoding") {
			continue
		}
		// Header names/values can come from mock config, scenario patches, or
		// templated/request-derived data; strip CR/LF before writing them
		// directly to the socket so a crafted value can't inject extra
		// header lines or split the response (net/http's own header writer
		// does this automatically for the non-hijacked path, but this raw
		// branch bypasses it entirely).
		_, _ = fmt.Fprintf(buf, "%s: %s\r\n", sanitizeHeaderLine(k), sanitizeHeaderLine(v))
	}
	if hasCSP := headerSet(headers, "Content-Security-Policy"); !hasCSP && isScriptableXML(contentType) {
		_, _ = fmt.Fprint(buf, "Content-Security-Policy: sandbox\r\n")
	}
	_, _ = fmt.Fprintf(buf, "Content-Length: %d\r\nContent-Type: %s\r\nX-Content-Type-Options: nosniff\r\n\r\n", claimedLen, contentType)
	_, _ = buf.WriteString(truncated)
	_ = buf.Flush()
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = conn.Close()
}

// writeStream writes a config.HTTPStream as a sequence of flushed events,
// sleeping each event's Delay beforehand. When the response's Content-Type
// header contains "text/event-stream" each event is framed as a Server-Sent
// Event (optional "event:"/"id:" lines, one "data:" line per line of
// rendered Data, then a blank line); otherwise the rendered Data is written
// and flushed as-is (plain chunked/flushed streaming, no SSE framing).
//
// If stream.KeepOpen is false (the default), the response ends normally
// once Events is exhausted — this matches a regular HTTP response's
// expected semantics and preserves prior behavior.
//
// If stream.KeepOpen is true, the response is NOT closed once Events is
// exhausted — the connection stays open and registered with the stream
// registry, so the management API's stream-push endpoint can deliver
// further ad-hoc events (or close the connection, optionally as an error)
// on top of what was configured. It only ends when the client disconnects
// (r.Context() is done) or the API explicitly closes it.
//
// If the ResponseWriter doesn't support http.Flusher (shouldn't happen with
// the standard net/http server used here), events are still written, just
// without incremental flushing.
//
// contentType is the Content-Type actually written to w (via w.Header(),
// after any default-guard applied by the caller) rather than the mock's
// raw, possibly-unset configured header value — so the SSE/HTML detection
// below always reflects what's really on the wire, instead of a stale
// snapshot that happens to coincide with it.
func (s *Server) writeStream(w http.ResponseWriter, r *http.Request, contentType string, stream *config.HTTPStream, reqCtx engine.RequestContext, matchedSource, matchedID string) {
	fl, _ := w.(http.Flusher)
	isSSE := strings.Contains(strings.ToLower(contentType), "text/event-stream")
	isHTML := engine.IsHTMLContentType(contentType)
	renderEvent := func(data string) string {
		if isHTML {
			return engine.RenderHTML(data, reqCtx)
		}
		return engine.Render(data, reqCtx)
	}

	write := func(ev config.HTTPStreamEvent, data string) {
		if isSSE {
			if ev.Event != "" {
				_, _ = fmt.Fprintf(w, "event: %s\n", ev.Event)
			}
			if ev.ID != "" {
				_, _ = fmt.Fprintf(w, "id: %s\n", ev.ID)
			}
			for _, line := range strings.Split(data, "\n") {
				_, _ = fmt.Fprintf(w, "data: %s\n", line)
			}
			_, _ = fmt.Fprint(w, "\n")
		} else {
			_, _ = fmt.Fprint(w, data)
		}
		if fl != nil {
			fl.Flush()
		}
	}

	if !stream.KeepOpen {
		// Default behavior: write the configured events in order and end
		// the response once they're exhausted.
		for _, ev := range stream.Events {
			if ev.Delay.Duration > 0 {
				time.Sleep(ev.Delay.Duration)
			}
			write(ev, renderEvent(ev.Data))
		}
		return
	}

	pushCh := make(chan string, 16)
	closeCh := make(chan string, 1)
	connID := fmt.Sprintf("http-%p", r)
	unregister := s.streams.Register(&streamregistry.Connection{
		Info: streamregistry.Info{ID: connID, Protocol: "http", MockID: matchedID, Source: matchedSource, StartedAt: time.Now()},
		Push: func(data string) error {
			select {
			case pushCh <- data:
				return nil
			default:
				return fmt.Errorf("push buffer full for stream connection %q", connID)
			}
		},
		Close: func(errMsg string) {
			select {
			case closeCh <- errMsg:
			default:
			}
		},
	})
	defer unregister()

	idx := 0
	for {
		var timerC <-chan time.Time
		var timer *time.Timer
		if idx < len(stream.Events) {
			timer = time.NewTimer(stream.Events[idx].Delay.Duration)
			timerC = timer.C
		}

		select {
		case <-r.Context().Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case errMsg := <-closeCh:
			if timer != nil {
				timer.Stop()
			}
			if errMsg != "" {
				write(config.HTTPStreamEvent{Event: "error"}, errMsg)
			}
			return
		case data := <-pushCh:
			if timer != nil {
				timer.Stop()
			}
			write(config.HTTPStreamEvent{}, data)
		case <-timerC:
			ev := stream.Events[idx]
			idx++
			write(ev, renderEvent(ev.Data))
		}
	}
}

// ListStreams returns info about every currently active (open, KeepOpen)
// HTTP streaming connection.
func (s *Server) ListStreams() []streamregistry.Info {
	return s.streams.List()
}

// PushStream delivers data as an ad-hoc chunk to either one specific
// streaming connection (connID) or every currently open connection serving
// the mock with id mockID of source ("" for the local config), in addition
// to whatever that connection's configured stream events already send. data is written verbatim (SSE-framed if the
// response's Content-Type is text/event-stream, raw otherwise) — it is not
// templated, and may be any text, not just JSON. Only connections opened
// with stream.keep_open: true can be targeted; others end on their own
// once their configured events are sent.
func (s *Server) PushStream(connID, source, mockID, data string) (int, error) {
	return s.streams.Push(connID, source, mockID, data)
}

// CloseStream ends either one specific streaming connection (connID) or
// every currently open connection serving mockID. If errMsg is non-empty,
// one final SSE "error" event carrying errMsg is written before the
// response ends.
func (s *Server) CloseStream(connID, source, mockID, errMsg string) (int, error) {
	return s.streams.CloseConn(connID, source, mockID, errMsg)
}
