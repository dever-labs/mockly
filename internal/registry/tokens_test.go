package registry_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

func sha(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func auth(tok string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + tok}
}

// TestOldConfigShapeUnchanged: a registry.yaml written before read scopes,
// expiry, admin and tokens_file existed loads and behaves as it did — every
// token reads every namespace of a private registry, and whoami answers the
// same bytes.
func TestOldConfigShapeUnchanged(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "registry.yaml")
	write(t, file, fmt.Sprintf(`storage: %s
private: true
metrics_listen: main
tokens:
  - name: ci
    sha256: %s
    publish: ["team", "team-*"]
  - name: reader
    sha256: %s
`, filepath.ToSlash(filepath.Join(dir, "storage")), sha("ci-secret"), sha("reader-secret")))
	cfg, err := registry.LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(t, func(c *registry.Config) { *c = *cfg })
	s.publishWith("ci-secret", "team/a:1.0.0")
	s.publishWith("ci-secret", "team-x/b:1.0.0")

	for tok, want := range map[string]string{
		"ci-secret":     `{"name":"ci","publish":["team","team-*"]}`,
		"reader-secret": `{"name":"reader"}`,
	} {
		resp, body := s.get("/v1/auth/whoami", tok)
		if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != want {
			t.Errorf("whoami %s: %d %s, want %s", tok, resp.StatusCode, body, want)
		}
		for _, p := range []string{"/v1/packs/team/a/index.json", "/v1/packs/team-x/b/1.0.0/manifest.json"} {
			if resp, body := s.get(p, tok); resp.StatusCode != http.StatusOK {
				t.Errorf("%s with %s: %d %s", p, tok, resp.StatusCode, body)
			}
		}
		var sr registry.SearchResponse
		_, body = s.get("/v1/search", tok)
		if err := json.Unmarshal(body, &sr); err != nil || sr.Total != 2 {
			t.Errorf("search with %s: %s", tok, body)
		}
	}
}

// publishWith publishes a freshly built pack as ref with token.
func (s *testServer) publishWith(token, refStr string) {
	s.t.Helper()
	ref := s.ref(refStr)
	if _, _, err := s.client(token).Publish(context.Background(), ref, buildPack(s.t, ref, "x", "d")); err != nil {
		s.t.Fatalf("publish %s: %v", refStr, err)
	}
}

func TestReadScopes(t *testing.T) {
	s := newServer(t, func(c *registry.Config) {
		c.Private = true
		c.Tokens = append(c.Tokens,
			registry.TokenConfig{Name: "shared-reader", SHA256: sha("shared-secret"), Read: []string{"shared", "pub-*"}},
			registry.TokenConfig{Name: "team-only", SHA256: sha("teamonly-secret"), Publish: []string{"team"}, Read: []string{}},
			registry.TokenConfig{Name: "nothing", SHA256: sha("nothing-secret"), Read: []string{}},
		)
	})
	for _, r := range []string{"team/a:1.0.0", "shared/b:1.0.0", "pub-x/c:1.0.0", "other/d:1.0.0"} {
		s.publish(r, "x")
	}
	all := []string{"other/d", "pub-x/c", "shared/b", "team/a"}
	cases := []struct {
		token string
		reads []string
	}{
		{adminToken, all},
		{readToken, all}, // no read list: every namespace, as before
		{"shared-secret", []string{"pub-x/c", "shared/b"}},
		{"teamonly-secret", []string{"team/a"}},
		{teamToken, all}, // publishes to team*, no read list
		{"nothing-secret", nil},
	}
	for _, c := range cases {
		t.Run(c.token, func(t *testing.T) {
			for _, p := range all {
				want := http.StatusOK
				if !slices.Contains(c.reads, p) {
					want = http.StatusNotFound
				}
				resp, body := s.get("/v1/packs/"+p+"/index.json", c.token)
				if resp.StatusCode != want {
					t.Errorf("%s index: %d %s, want %d", p, resp.StatusCode, body, want)
				}
				resp, body = s.get("/v1/packs/"+p+"/1.0.0/pack.tar.gz", c.token)
				if resp.StatusCode != want {
					t.Errorf("%s tarball: %d, want %d", p, resp.StatusCode, want)
				}
				if want == http.StatusNotFound {
					// Indistinguishable from a pack that doesn't exist.
					mresp, missing := s.get("/v1/packs/nosuch/pack/1.0.0/pack.tar.gz", adminToken)
					if errorBody(t, resp, body) != errorBody(t, mresp, missing) {
						t.Errorf("%s: 404 body %q, a missing pack's is %q", p, body, missing)
					}
				}
			}
			_, body := s.get("/v1/search", c.token)
			var sr registry.SearchResponse
			if err := json.Unmarshal(body, &sr); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, r := range sr.Results {
				got = append(got, r.Name)
			}
			if !slices.Equal(got, c.reads) || sr.Total != len(c.reads) {
				t.Errorf("search: %v (total %d), want %v", got, sr.Total, c.reads)
			}
		})
	}
	// whoami shows the read list on a private registry.
	_, body := s.get("/v1/auth/whoami", "shared-secret")
	var id pack.Identity
	if err := json.Unmarshal(body, &id); err != nil || !slices.Equal(id.Read, []string{"shared", "pub-*"}) {
		t.Errorf("whoami: %s", body)
	}
	_, body = s.get("/v1/auth/whoami", "nothing-secret")
	if !strings.Contains(string(body), `"read":[]`) {
		t.Errorf("whoami of a token reading nothing: %s", body)
	}
}

// TestReadScopesPublicRegistry: on a public registry read lists do nothing
// (anyone reads everything), and the server says so at startup.
func TestReadScopesPublicRegistry(t *testing.T) {
	var logs syncBuffer
	s := newServerLogging(t, func(c *registry.Config) {
		c.Tokens = append(c.Tokens, registry.TokenConfig{Name: "scoped", SHA256: sha("scoped-secret"), Read: []string{"shared"}})
	}, &logs)
	s.publish("other/d:1.0.0", "x")
	if resp, _ := s.get("/v1/packs/other/d/index.json", "scoped-secret"); resp.StatusCode != http.StatusOK {
		t.Errorf("public read with a scoped token: %d", resp.StatusCode)
	}
	if !strings.Contains(logs.String(), "token sets read, which has no effect") {
		t.Errorf("no warning about read on a public registry:\n%s", logs.String())
	}
}

func TestTokenExpiry(t *testing.T) {
	expires := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	clock := &testClock{now: expires.Add(-15 * 24 * time.Hour)}
	var logs syncBuffer
	s := newServerLogging(t, func(c *registry.Config) {
		c.Tokens = append(c.Tokens, registry.TokenConfig{Name: "temp", SHA256: sha("temp-secret"), Publish: []string{"temp"}, Expires: expires.Format(time.RFC3339)})
	}, &logs)
	s.srv.SetClock(clock.Now)

	if got := metricValue(gatherMetrics(t, s.srv), `mockly_registry_token_expiry_timestamp_seconds{token="temp"}`); got != float64(expires.Unix()) {
		t.Errorf("expiry gauge = %v, want %d", got, expires.Unix())
	}
	if strings.Contains(gatherMetrics(t, s.srv), `token_expiry_timestamp_seconds{token="admin"}`) {
		t.Error("a token without expiry has an expiry series")
	}

	clock.now = expires.Add(-time.Second)
	resp, body := s.get("/v1/auth/whoami", "temp-secret")
	var id pack.Identity
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &id) != nil || id.Expires == nil || !id.Expires.Equal(expires) {
		t.Fatalf("whoami a second before expiry: %d %s", resp.StatusCode, body)
	}
	s.publishWith("temp-secret", "temp/a:1.0.0")

	clock.now = expires // the boundary itself is expired
	resp, body = s.get("/v1/auth/whoami", "temp-secret")
	if resp.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(errorBody(t, resp, body), "token expired") {
		t.Errorf("whoami at expiry: %d %s", resp.StatusCode, body)
	}
	resp, body = s.do(http.MethodPut, "/v1/packs/temp/a/1.0.1", strings.NewReader("x"), auth("temp-secret"))
	if resp.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(errorBody(t, resp, body), "token expired") {
		t.Errorf("publish at expiry: %d %s", resp.StatusCode, body)
	}
	// A public read with it is an anonymous read, as with an unknown token.
	if resp, _ := s.get("/v1/packs/temp/a/index.json", "temp-secret"); resp.StatusCode != http.StatusOK {
		t.Errorf("public read with an expired token: %d", resp.StatusCode)
	}

	// The 14-day warning, which every load of the tokens (here a reload)
	// gives.
	clock.now = expires.Add(-13 * 24 * time.Hour)
	if err := s.srv.Reload("test"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "token expires soon") || !strings.Contains(logs.String(), "token=temp") {
		t.Errorf("no expiry warning within 14 days:\n%s", logs.String())
	}
}

// TestTokenExpiryWarningRepeatsDaily: the expiry warnings given when the
// tokens are loaded are repeated once a day while the server runs (on a
// look at the watched files), not on every look.
func TestTokenExpiryWarningRepeatsDaily(t *testing.T) {
	start := time.Now()
	clock := &testClock{now: start}
	var logs syncBuffer
	s := newServerLogging(t, func(c *registry.Config) {
		c.Tokens = append(c.Tokens, registry.TokenConfig{Name: "temp", SHA256: sha("temp-secret"), Expires: start.Add(10 * 24 * time.Hour).Format(time.RFC3339)})
	}, &logs)
	s.srv.SetClock(clock.Now)
	warnings := func() int { return strings.Count(logs.String(), "token expires soon") }
	if got := warnings(); got != 1 {
		t.Fatalf("%d expiry warnings at startup, want 1:\n%s", got, logs.String())
	}
	for _, tc := range []struct {
		after time.Duration
		want  int
	}{
		{time.Minute, 1},
		{23 * time.Hour, 1},
		{24*time.Hour + time.Minute, 2}, // a day after the startup warning
		{25 * time.Hour, 2},
		{48 * time.Hour, 2}, // a day after the second: not yet
		{48*time.Hour + 2*time.Minute, 3},
	} {
		clock.mu.Lock()
		clock.now = start.Add(tc.after)
		clock.mu.Unlock()
		s.srv.PollConfig()
		if got := warnings(); got != tc.want {
			t.Fatalf("%v after startup: %d expiry warnings, want %d", tc.after, got, tc.want)
		}
	}
}

func TestTokenExpiryPrivate(t *testing.T) {
	expires := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	s := newServer(t, func(c *registry.Config) {
		c.Private = true
		c.Tokens = append(c.Tokens, registry.TokenConfig{Name: "temp", SHA256: sha("temp-secret"), Expires: expires.Format(time.RFC3339)})
	})
	s.srv.SetClock(func() time.Time { return expires.Add(time.Hour) })
	resp, body := s.get("/v1/search", "temp-secret")
	if resp.StatusCode != http.StatusUnauthorized || !strings.HasPrefix(errorBody(t, resp, body), "token expired") {
		t.Errorf("private read with an expired token: %d %s", resp.StatusCode, body)
	}
}

func TestTokenConfigValidation(t *testing.T) {
	dir := t.TempDir()
	tf := filepath.Join(dir, "tokens.yaml")
	for name, c := range map[string]struct {
		cfg     registry.Config
		file    string
		wantErr string
	}{
		"bad read glob":   {cfg: registry.Config{Tokens: []registry.TokenConfig{{Name: "a", SHA256: sha("a"), Read: []string{"["}}}}, wantErr: "bad read pattern"},
		"bad expires":     {cfg: registry.Config{Tokens: []registry.TokenConfig{{Name: "a", SHA256: sha("a"), Expires: "tomorrow"}}}, wantErr: "RFC 3339"},
		"dup across file": {cfg: registry.Config{Tokens: []registry.TokenConfig{{Name: "a", SHA256: sha("a")}}, TokensFile: tf}, file: "tokens:\n  - name: a\n    sha256: " + sha("b") + "\n", wantErr: `duplicate token name "a"`},
		"same secret":     {cfg: registry.Config{Tokens: []registry.TokenConfig{{Name: "a", SHA256: sha("a")}}, TokensFile: tf}, file: "tokens:\n  - name: b\n    sha256: " + sha("a") + "\n", wantErr: "are the same token"},
		"unknown key":     {cfg: registry.Config{TokensFile: tf}, file: "tokens:\n  - name: b\n    sha256: " + sha("a") + "\n    publsh: [x]\n", wantErr: "field publsh not found"},
		"missing file":    {cfg: registry.Config{TokensFile: filepath.Join(dir, "nope.yaml")}, wantErr: "tokens_file"},
		"empty file ok":   {cfg: registry.Config{TokensFile: tf}, file: ""},
		"past expiry ok":  {cfg: registry.Config{Tokens: []registry.TokenConfig{{Name: "a", SHA256: sha("a"), Expires: "2001-01-01T00:00:00Z"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			write(t, tf, c.file)
			c.cfg.Storage = dir
			err := c.cfg.Validate()
			if c.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
		})
	}
}

// reloadServer is a server whose tokens come from a tokens_file and a
// loader the test controls.
func reloadServer(t *testing.T, tokens string, logs *syncBuffer) (*testServer, string) {
	t.Helper()
	tf := filepath.Join(t.TempDir(), "tokens.yaml")
	write(t, tf, tokens)
	var w io.Writer
	if logs != nil {
		w = logs
	}
	s := newServerLogging(t, func(c *registry.Config) {
		c.Tokens = nil
		c.TokensFile = tf
	}, w)
	return s, tf
}

func tokenYAML(entries ...string) string {
	var b strings.Builder
	b.WriteString("tokens:\n")
	for _, e := range entries {
		name, scope, _ := strings.Cut(e, "=")
		fmt.Fprintf(&b, "  - name: %s\n    sha256: %s\n    publish: [%q]\n", name, sha(name+"-secret"), scope)
	}
	return b.String()
}

func TestReloadTokensFile(t *testing.T) {
	var logs syncBuffer
	s, tf := reloadServer(t, tokenYAML("alice=alice", "bob=bob"), &logs)
	status := func(tok string) int {
		resp, _ := s.get("/v1/auth/whoami", tok)
		return resp.StatusCode
	}
	if status("alice-secret") != 200 || status("bob-secret") != 200 || status("carol-secret") != 401 {
		t.Fatal("initial tokens not in force")
	}

	// Unchanged content: nothing happens.
	s.srv.PollConfig()
	if got := metricValue(gatherMetrics(t, s.srv), `mockly_registry_config_reloads_total{outcome="success"}`); got != 0 {
		t.Errorf("a poll with nothing changed reloaded (%v)", got)
	}

	// Bob removed, carol added, alice moved to another namespace.
	write(t, tf, tokenYAML("alice=elsewhere", "carol=carol"))
	s.srv.PollConfig()
	if status("bob-secret") != 401 {
		t.Error("a removed token is still accepted after the reload")
	}
	if status("carol-secret") != 200 {
		t.Error("an added token is not accepted after the reload")
	}
	resp, body := s.do(http.MethodPut, "/v1/packs/alice/a/1.0.0", strings.NewReader("x"), auth("alice-secret"))
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("publish with alice's old scope after the reload: %d %s", resp.StatusCode, body)
	}
	m := gatherMetrics(t, s.srv)
	if got := metricValue(m, `mockly_registry_config_reloads_total{outcome="success"}`); got != 1 {
		t.Errorf("reloads success = %v, want 1", got)
	}
	if got := metricValue(m, "mockly_registry_config_last_reload_success_timestamp_seconds"); got < float64(time.Now().Add(-time.Minute).Unix()) {
		t.Errorf("last reload timestamp = %v", got)
	}
	if !strings.Contains(logs.String(), "reloaded tokens") || !strings.Contains(logs.String(), "removed=bob") {
		t.Errorf("no reload log line:\n%s", logs.String())
	}

	// A broken file keeps the tokens in force.
	write(t, tf, "tokens:\n  - name: dave\n    sha256: nothex\n")
	s.srv.PollConfig()
	if status("carol-secret") != 200 || status("dave-secret") != 401 {
		t.Error("a failed reload changed the tokens in force")
	}
	if got := metricValue(gatherMetrics(t, s.srv), `mockly_registry_config_reloads_total{outcome="error"}`); got != 1 {
		t.Errorf("reloads error = %v, want 1", got)
	}
	if !strings.Contains(logs.String(), "tokens in force are unchanged") {
		t.Errorf("no failed-reload log line:\n%s", logs.String())
	}
	// It is not retried until the content changes again.
	s.srv.PollConfig()
	if got := metricValue(gatherMetrics(t, s.srv), `mockly_registry_config_reloads_total{outcome="error"}`); got != 1 {
		t.Errorf("an unchanged broken file was reloaded again (%v)", got)
	}
	// A missing file is a failed reload too.
	if err := os.Remove(tf); err != nil {
		t.Fatal(err)
	}
	s.srv.PollConfig()
	if status("carol-secret") != 200 {
		t.Error("a missing tokens_file dropped the tokens in force")
	}
}

// TestReloadOtherKeysNeedRestart: only tokens reload; another changed key is
// logged and ignored.
func TestReloadOtherKeysNeedRestart(t *testing.T) {
	var logs syncBuffer
	s := newServerLogging(t, nil, &logs)
	var private atomic.Bool
	s.srv.WatchConfig(func() (*registry.Config, error) {
		c := registry.Config{Storage: s.storage, MetricsListen: registry.MetricsOnMain, Private: private.Load(),
			Tokens: []registry.TokenConfig{{Name: "new", SHA256: sha("new-secret"), Publish: []string{"*"}}}}
		return &c, nil
	})
	private.Store(true)
	if err := s.srv.Reload("test"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "only read at startup") || !strings.Contains(logs.String(), "keys=private") {
		t.Errorf("no needs-restart warning naming the key:\n%s", logs.String())
	}
	// Still public: the private flag was not applied.
	s.publishWith("new-secret", "x/y:1.0.0")
	if resp, _ := s.get("/v1/search", ""); resp.StatusCode != http.StatusOK {
		t.Errorf("a reload applied private: %d", resp.StatusCode)
	}
	if resp, _ := s.get("/v1/auth/whoami", adminToken); resp.StatusCode != http.StatusUnauthorized {
		t.Error("a token the reloaded config drops is still accepted")
	}
}

// TestReloadConcurrentAuth swaps the token set while requests authenticate
// (run with -race): a token in every set is always accepted, and the one
// that comes and goes is accepted or refused, never anything else.
func TestReloadConcurrentAuth(t *testing.T) {
	s, tf := reloadServer(t, tokenYAML("stable=s", "flip=f"), nil)
	h := s.srv.Handler()
	var stop atomic.Bool
	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tok := "stable-secret"
			if i%2 == 1 {
				tok = "flip-secret"
			}
			for !stop.Load() {
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, "/v1/auth/whoami", nil)
				req.Header.Set("Authorization", "Bearer "+tok)
				h.ServeHTTP(rec, req)
				if rec.Code != 200 && (tok == "stable-secret" || rec.Code != 401) {
					select {
					case errs <- fmt.Sprintf("%s: %d %s", tok, rec.Code, rec.Body):
					default:
					}
					return
				}
			}
		}()
	}
	for i := range 50 {
		if i%2 == 0 {
			write(t, tf, tokenYAML("stable=s"))
		} else {
			write(t, tf, tokenYAML("stable=s", "flip=f"))
		}
		if err := s.srv.Reload("test"); err != nil {
			t.Fatal(err)
		}
	}
	stop.Store(true)
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

// TestServeWatchesTokensFile: a running server picks up a changed
// tokens_file on its own (the 30s poll, shortened here), with no signal —
// the way it works on Windows and when a Kubernetes ConfigMap is updated.
func TestServeWatchesTokensFile(t *testing.T) {
	tf := filepath.Join(t.TempDir(), "tokens.yaml")
	write(t, tf, tokenYAML("alice=alice"))
	s := serveWith(t, func(c *registry.Config) { c.Tokens, c.TokensFile = nil, tf },
		func(srv *registry.Server) { srv.SetReloadInterval(10 * time.Millisecond) })
	whoami := func(tok string) int {
		req, _ := http.NewRequest(http.MethodGet, s.url()+"/v1/auth/whoami", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close() //nolint:errcheck,gosec
		return resp.StatusCode
	}
	if whoami("bob-secret") != http.StatusUnauthorized {
		t.Fatal("bob accepted before being added")
	}
	write(t, tf, tokenYAML("bob=bob"))
	deadline := time.Now().Add(10 * time.Second)
	for whoami("bob-secret") != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatalf("the changed tokens_file was never picked up:\n%s", s.logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if whoami("alice-secret") != http.StatusUnauthorized {
		t.Error("alice still accepted after being removed")
	}
}
