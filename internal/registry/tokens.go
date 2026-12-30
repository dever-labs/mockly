package registry

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	// DefaultReloadInterval is how often the config file and tokens_file are
	// looked at for a change of content.
	DefaultReloadInterval = 30 * time.Second
	// expiryWarning is how far ahead a token's expiry is warned about.
	expiryWarning = 14 * 24 * time.Hour
	// expiryWarnEvery is how often the expiry warnings are repeated while
	// the server runs.
	expiryWarnEvery = 24 * time.Hour
)

// Reload outcome labels for the config_reloads_total metric.
const (
	reloadSuccess = "success"
	reloadError   = "error"
)

// ConfigLoader returns the configuration as it would be loaded now: what a
// reload takes the tokens from.
type ConfigLoader func() (*Config, error)

// tokenList is the set of accepted tokens in force. It is replaced as a
// whole by a reload, never changed in place, so a request holding a *token
// from it keeps a consistent view.
func (s *Server) tokenList() []token {
	if p := s.tokens.Load(); p != nil {
		return *p
	}
	return nil
}

// authState is what instrument found about a request's credentials.
type authState struct {
	// tok is the accepted token, nil for an anonymous request, an unknown
	// token or an expired one.
	tok *token
	// expired is the token presented when it is known but has expired.
	expired *token
}

// authenticate returns the token presented on r. The scheme is matched
// case-insensitively, as RFC 9110 requires.
func (s *Server) authenticate(r *http.Request) authState {
	scheme, raw, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	raw = strings.TrimSpace(raw)
	if !ok || !strings.EqualFold(scheme, "Bearer") || raw == "" {
		return authState{}
	}
	digest := sha256.Sum256([]byte(raw))
	tokens := s.tokenList()
	var found *token
	for i := range tokens {
		// Compare against every token so timing doesn't reveal which matched.
		if subtle.ConstantTimeCompare(digest[:], tokens[i].digest[:]) == 1 {
			found = &tokens[i]
		}
	}
	if found != nil && found.expired(s.now()) {
		return authState{expired: found}
	}
	return authState{tok: found}
}

// requestAuth returns what r was authenticated as.
func (s *Server) requestAuth(r *http.Request) authState {
	if st, ok := r.Context().Value(tokenKey{}).(authState); ok {
		return st
	}
	return s.authenticate(r) // a handler reached without instrument
}

// requestToken returns the token r was authenticated with, or nil.
func (s *Server) requestToken(r *http.Request) *token { return s.requestAuth(r).tok }

// unauthorizedRequest answers 401: "token expired" when r presented a
// token that has, msg otherwise.
func (s *Server) unauthorizedRequest(w http.ResponseWriter, r *http.Request, msg string) {
	if t := s.requestAuth(r).expired; t != nil {
		unauthorized(w, fmt.Sprintf("token expired: token %q expired at %s; ask the registry operator for a new one", t.name, t.expires.UTC().Format(time.RFC3339)))
		return
	}
	unauthorized(w, msg)
}

// ── reload ──────────────────────────────────────────────────────────────

// WatchConfig makes the server reload its tokens from load — on Reload (the
// command wires SIGHUP to it) and, once Serve runs, whenever the content of
// one of files or of the tokens_file changes (looked at every 30s). Call it
// before Serve. Without it a reload re-reads only the tokens_file.
func (s *Server) WatchConfig(load ConfigLoader, files ...string) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	s.loader = load
	s.watchFiles = files
	s.watchHash = s.hashWatched()
}

// watched is every file whose content a change of triggers a reload.
func (s *Server) watched() []string {
	files := append([]string(nil), s.watchFiles...)
	if s.loaded.TokensFile != "" {
		files = append(files, s.loaded.TokensFile)
	}
	return files
}

// hashWatched is a digest of the content of every watched file (a missing
// or unreadable one counts as a content of its own).
func (s *Server) hashWatched() [sha256.Size]byte {
	h := sha256.New()
	for _, f := range s.watched() {
		data, err := os.ReadFile(f) //nolint:gosec // the operator's own config files
		_, _ = fmt.Fprintf(h, "%s\x00%t\x00%d\x00", f, err == nil, len(data))
		h.Write(data)
	}
	var out [sha256.Size]byte
	copy(out[:], h.Sum(nil))
	return out
}

// pollConfig reloads if a watched file's content changed since the last
// look, and repeats the expiry warnings once a day.
func (s *Server) pollConfig() {
	s.reloadMu.Lock()
	sum := s.hashWatched()
	changed := sum != s.watchHash
	s.watchHash = sum
	s.reloadMu.Unlock()
	if changed {
		_ = s.Reload("file changed")
	}
	if now := s.now(); now.Sub(time.Unix(0, s.lastExpiryWarn.Load())) >= expiryWarnEvery {
		s.warnTokens(s.tokenList())
	}
}

// watchConfig polls the watched files until the server is closed.
func (s *Server) watchConfig() {
	every := s.reloadEvery
	if every <= 0 {
		return
	}
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-t.C:
				s.pollConfig()
			}
		}
	}()
}

// Reload replaces the accepted tokens — their secrets, scopes, expiry and
// admin flags — with those of the configuration as it is now (see
// WatchConfig). Nothing else is reloaded: any other key that changed is
// logged as needing a restart and ignored. A configuration that can't be
// used leaves the tokens in force unchanged, and the error is returned (and
// logged). trigger says why, for the log.
func (s *Server) Reload(trigger string) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	err := s.reload(trigger)
	if err != nil {
		s.metrics.reloads.WithLabelValues(reloadError).Inc()
		s.log.Error("reloading tokens failed; the tokens in force are unchanged", "trigger", trigger, "err", err)
		return err
	}
	s.metrics.reloads.WithLabelValues(reloadSuccess).Inc()
	s.metrics.lastReload.SetToCurrentTime()
	return nil
}

func (s *Server) reload(trigger string) error {
	cfg := s.loaded
	if s.loader != nil {
		c, err := s.loader()
		if err != nil {
			return err
		}
		if c == nil {
			return errors.New("registry: no configuration")
		}
		cfg = *c
	}
	if keys := restartKeys(s.loaded, cfg); len(keys) > 0 {
		s.log.Warn("configuration changed in keys that are only read at startup; they are ignored until the registry is restarted (only tokens are reloaded)",
			"keys", strings.Join(keys, ","))
	}
	// The tokens_file named at startup is the one watched, and read.
	cfg.TokensFile = s.loaded.TokensFile
	tokens, err := cfg.resolveTokens()
	if err != nil {
		return err
	}
	old := s.tokenList()
	s.tokens.Store(&tokens)
	added, removed, changed := diffTokens(old, tokens)
	s.log.Info("reloaded tokens", "trigger", trigger, "tokens", len(tokens),
		"added", strings.Join(added, ","), "removed", strings.Join(removed, ","), "changed", strings.Join(changed, ","))
	s.warnTokens(tokens)
	return nil
}

// restartKeys lists the registry.yaml keys whose values differ between a
// and b, other than the tokens.
func restartKeys(a, b Config) []string {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	var keys []string
	for i := range va.NumField() {
		f := va.Type().Field(i)
		if f.Name == "Tokens" {
			continue
		}
		if !reflect.DeepEqual(va.Field(i).Interface(), vb.Field(i).Interface()) {
			name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			keys = append(keys, name)
		}
	}
	return keys
}

// diffTokens names the tokens added, removed and changed (secret, scopes,
// expiry or admin) between two sets.
func diffTokens(old, fresh []token) (added, removed, changed []string) {
	byName := map[string]*token{}
	for i := range old {
		byName[old[i].name] = &old[i]
	}
	for i := range fresh {
		t := &fresh[i]
		o, ok := byName[t.name]
		switch {
		case !ok:
			added = append(added, t.name)
		case !reflect.DeepEqual(*o, *t):
			changed = append(changed, t.name)
		}
		delete(byName, t.name)
	}
	for i := range old {
		if _, gone := byName[old[i].name]; gone {
			removed = append(removed, old[i].name)
		}
	}
	return added, removed, changed
}

// warnTokens logs what an operator should know about a set of tokens:
// those that have expired or expire within 14 days, and read lists that do
// nothing because the registry is public.
func (s *Server) warnTokens(tokens []token) {
	now := s.now()
	s.lastExpiryWarn.Store(now.UnixNano())
	for i := range tokens {
		t := &tokens[i]
		switch {
		case t.expires.IsZero():
		case t.expired(now):
			s.log.Warn("token has expired and is refused", "token", t.name, "expired_at", t.expires.UTC().Format(time.RFC3339))
		case t.expires.Sub(now) < expiryWarning:
			s.log.Warn("token expires soon", "token", t.name, "expires_at", t.expires.UTC().Format(time.RFC3339),
				"expires_in", t.expires.Sub(now).Round(time.Minute).String())
		}
		if t.read != nil && !s.cfg.Private {
			s.log.Warn("token sets read, which has no effect: this registry isn't private, so anyone may read every namespace", "token", t.name)
		}
	}
}

// ── metrics ─────────────────────────────────────────────────────────────

// tokenExpiryCollector exports each token's expiry, from the set in force
// at scrape time (so a reload never leaves a removed token's series behind).
type tokenExpiryCollector struct {
	s    *Server
	desc *prometheus.Desc
}

func newTokenExpiryCollector(s *Server) *tokenExpiryCollector {
	return &tokenExpiryCollector{s: s, desc: prometheus.NewDesc("mockly_registry_token_expiry_timestamp_seconds",
		"When each token that has an expiry (tokens[].expires) stops being accepted, as a Unix time. Tokens without one are not listed.",
		[]string{"token"}, nil)}
}

func (c *tokenExpiryCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *tokenExpiryCollector) Collect(ch chan<- prometheus.Metric) {
	for _, t := range c.s.tokenList() {
		if !t.expires.IsZero() {
			ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(t.expires.Unix()), t.name)
		}
	}
}
