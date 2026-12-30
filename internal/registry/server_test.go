package registry_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

const (
	adminToken = "admin-secret"
	teamToken  = "team-secret"
	readToken  = "read-secret"
)

func TestMain(m *testing.M) {
	if storage := os.Getenv(lockHelperEnv); storage != "" {
		lockHelperMain(storage)
		return
	}
	// Never read the developer's real session store.
	dir, err := os.MkdirTemp("", "mockly-registry-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("MOCKLY_SESSIONS_FILE", filepath.Join(dir, "sessions.json")) //nolint:errcheck,gosec
	code := m.Run()
	os.RemoveAll(dir) //nolint:errcheck,gosec
	os.Exit(code)
}

type testServer struct {
	t       *testing.T
	srv     *registry.Server
	ts      *httptest.Server
	host    string
	storage string
}

func newServer(t *testing.T, mutate func(*registry.Config)) *testServer {
	t.Helper()
	return newServerLogging(t, mutate, nil)
}

// newServerLogging is newServer with the server's log written to logw (in
// the configured format), or discarded when logw is nil.
func newServerLogging(t *testing.T, mutate func(*registry.Config), logw io.Writer) *testServer {
	t.Helper()
	t.Setenv("TEST_ADMIN_TOKEN", adminToken)
	t.Setenv("TEST_TEAM_TOKEN", teamToken)
	t.Setenv("TEST_READ_TOKEN", readToken)
	cfg := registry.Config{
		Storage:       t.TempDir(),
		MetricsListen: registry.MetricsOnMain,
		Tokens: []registry.TokenConfig{
			{Name: "admin", Env: "TEST_ADMIN_TOKEN", Publish: []string{"*"}},
			{Name: "team", Env: "TEST_TEAM_TOKEN", Publish: []string{"team", "team-*"}},
			{Name: "reader", Env: "TEST_READ_TOKEN"},
		},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	var log *slog.Logger
	if logw != nil {
		var err error
		if log, err = registry.NewLogger(cfg, logw); err != nil {
			t.Fatal(err)
		}
	}
	srv, err := registry.New(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close) // after ts.Close below: cleanups run last-in-first-out
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	u, _ := url.Parse(ts.URL)
	return &testServer{t: t, srv: srv, ts: ts, host: u.Host, storage: cfg.Storage}
}

// do sends a request with arbitrary method, headers and body.
func (s *testServer) do(method, path string, body io.Reader, headers map[string]string) (*http.Response, []byte) {
	s.t.Helper()
	req, err := http.NewRequest(method, s.ts.URL+path, body)
	if err != nil {
		s.t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	data, _ := io.ReadAll(resp.Body)
	return resp, data
}

// publish publishes a freshly built pack as ref with the admin token.
func (s *testServer) publish(refStr, body string) pack.Reference {
	s.t.Helper()
	ref := s.ref(refStr)
	if _, _, err := s.client(adminToken).Publish(context.Background(), ref, buildPack(s.t, ref, body, "d")); err != nil {
		s.t.Fatalf("publish %s: %v", refStr, err)
	}
	return ref
}

// errorBody decodes the API's {"error": "..."} shape, failing the test if a
// response isn't that.
func errorBody(t *testing.T, resp *http.Response, body []byte) string {
	t.Helper()
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("%s %s: Content-Type %q, want application/json (body %q)", resp.Request.Method, resp.Request.URL.Path, ct, body)
	}
	var e struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err != nil || e.Error == "" {
		t.Fatalf("%s %s: body %q is not {\"error\": ...}", resp.Request.Method, resp.Request.URL.Path, body)
	}
	return e.Error
}

// client talks to this server with the given token ("" = anonymous).
func (s *testServer) client(token string) *pack.Client {
	c := pack.NewClient()
	c.Token = func(context.Context, string) (string, error) { return token, nil }
	return c
}

// skipIfRoot skips tests that rely on file permissions being enforced.
func skipIfRoot(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory modes do not stop reads or writes on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("file permissions are not enforced for root")
	}
}

func (s *testServer) ref(str string) pack.Reference {
	s.t.Helper()
	r, err := pack.ParseReference(s.host + "/" + str)
	if err != nil {
		s.t.Fatal(err)
	}
	return r
}

func (s *testServer) get(path, token string) (*http.Response, []byte) {
	s.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, s.ts.URL+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(resp.Body)
	return resp, body
}

// buildPack builds a tarball tagged ref whose single HTTP mock returns body.
func buildPack(t *testing.T, ref pack.Reference, body, description string, tags ...string) []byte {
	t.Helper()
	dir := t.TempDir()
	tagYAML := ""
	if len(tags) > 0 {
		tagYAML = "tags: [" + strings.Join(tags, ", ") + "]\n"
	}
	write(t, filepath.Join(dir, "pack.yaml"), fmt.Sprintf("description: %q\nowner: owners\n%s", description, tagYAML))
	write(t, filepath.Join(dir, "mockly.yaml"), fmt.Sprintf(`
protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: m
        request: {method: GET, path: /x}
        response: {status: 200, body: %q}
`, body))
	res, err := pack.Build(dir, ref, pack.BuildOptions{OutputPath: filepath.Join(dir, "out.tar.gz")})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(res.TarballPath)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func write(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func install(t *testing.T, ref pack.Reference, token string) ([]pack.Installed, *pack.LockFile, error) {
	t.Helper()
	c := pack.NewClient()
	c.Token = func(context.Context, string) (string, error) { return token, nil }
	in := &pack.Installer{Client: c}
	return in.Install(context.Background(), []pack.Spec{{Ref: ref}}, nil, pack.InstallOptions{})
}

func TestPublishThenInstall(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	s := newServer(t, nil)
	ref := s.ref("team/api:1.0.0")
	tb := buildPack(t, ref, "v1", "the api")

	m, created, err := s.client(teamToken).Publish(context.Background(), ref, tb)
	if err != nil || !created {
		t.Fatalf("publish: created=%v err=%v", created, err)
	}
	if m.Tarball == nil || m.Tarball.SizeBytes != int64(len(tb)) {
		t.Fatalf("manifest tarball = %+v", m.Tarball)
	}

	// Identical bytes again: idempotent, not created.
	if _, created, err := s.client(teamToken).Publish(context.Background(), ref, tb); err != nil || created {
		t.Fatalf("republish: created=%v err=%v", created, err)
	}
	// Different bytes for the same tag: immutable.
	other := buildPack(t, ref, "changed", "the api")
	if _, _, err := s.client(teamToken).Publish(context.Background(), ref, other); !errors.Is(err, pack.ErrVersionExists) {
		t.Fatalf("overwrite: err = %v, want ErrVersionExists", err)
	}

	// The served read path is byte-identical to the storage directory, so a
	// static host pointed at it serves the same thing.
	for _, p := range []string{"team/api/index.json", "team/api/1.0.0/manifest.json", "team/api/1.0.0/info.json", "team/api/1.0.0/pack.tar.gz"} {
		resp, body := s.get("/v1/packs/"+p, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %s", p, resp.Status)
		}
		disk, err := os.ReadFile(filepath.Join(s.storage, "v1", "packs", filepath.FromSlash(p)))
		if err != nil || !bytes.Equal(body, disk) {
			t.Fatalf("GET %s differs from storage (err %v)", p, err)
		}
	}

	installed, lock, err := install(t, s.ref("team/api:^1.0.0"), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(installed) != 1 || lock.Packs[0].ResolvedTag != "1.0.0" || lock.Packs[0].Integrity != "sha256-"+m.Tarball.SHA256 {
		t.Fatalf("install: %+v / %+v", installed, lock.Packs)
	}
}

func TestPublishAuthorization(t *testing.T) {
	s := newServer(t, nil)
	ref := s.ref("team/api:1.0.0")
	tb := buildPack(t, ref, "v1", "d")
	ctx := context.Background()

	if _, _, err := s.client("").Publish(ctx, ref, tb); err == nil || !strings.Contains(err.Error(), "mockly auth login "+s.host) {
		t.Fatalf("anonymous: err = %v, want an auth-login hint", err)
	}
	if _, _, err := s.client("wrong").Publish(ctx, ref, tb); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("unknown token: err = %v, want 401", err)
	}
	if _, _, err := s.client(readToken).Publish(ctx, ref, tb); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("read-only token: err = %v, want 403", err)
	}
	otherRef := s.ref("payments/api:1.0.0")
	if _, _, err := s.client(teamToken).Publish(ctx, otherRef, buildPack(t, otherRef, "v1", "d")); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("team token on another namespace: err = %v, want 403", err)
	}
	globRef := s.ref("team-x/api:1.0.0")
	if _, _, err := s.client(teamToken).Publish(ctx, globRef, buildPack(t, globRef, "v1", "d")); err != nil {
		t.Fatalf("team token on team-*: %v", err)
	}
	if _, _, err := s.client(adminToken).Publish(ctx, otherRef, buildPack(t, otherRef, "v1", "d")); err != nil {
		t.Fatalf("admin token: %v", err)
	}
}

func TestPublishRejectsBadUploads(t *testing.T) {
	s := newServer(t, nil)
	ctx := context.Background()
	c := s.client(adminToken)

	built := buildPack(t, s.ref("team/a:1.0.0"), "v1", "d")
	if _, _, err := c.Publish(ctx, s.ref("team/b:1.0.0"), built); err == nil || !strings.Contains(err.Error(), "built as team/a:1.0.0") {
		t.Fatalf("mismatched ref: err = %v", err)
	}
	if _, _, err := c.Publish(ctx, s.ref("team/a:1.0.0"), []byte("not a tarball")); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("garbage: err = %v, want 400", err)
	}
	if _, err := os.Stat(filepath.Join(s.storage, "v1", "packs", "team")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a rejected upload left files behind: %v", err)
	}

	req, _ := http.NewRequest(http.MethodPut, s.ts.URL+"/v1/packs/team/a/1.0.0", bytes.NewReader(make([]byte, pack.MaxTarballBytes+1)))
	req.Header.Set("Authorization", "Bearer "+adminToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close() //nolint:errcheck,gosec
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload: %s", resp.Status)
	}

	for _, tag := range []string{"^1.0.0", "latest", "1.0"} {
		req, _ := http.NewRequest(http.MethodPut, s.ts.URL+"/v1/packs/team/a/"+url.PathEscape(tag), bytes.NewReader(built))
		req.Header.Set("Authorization", "Bearer "+adminToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close() //nolint:errcheck,gosec
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("PUT tag %q: %s, want 400", tag, resp.Status)
		}
	}
}

func TestReadPathRejectsInvalidSegments(t *testing.T) {
	s := newServer(t, nil)
	ref := s.ref("team/api:1.0.0")
	if _, _, err := s.client(adminToken).Publish(context.Background(), ref, buildPack(t, ref, "v1", "d")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		"/v1/packs/Team/api/index.json",
		"/v1/packs/team/api/latest/manifest.json",
		"/v1/packs/team/api/^1.0.0/manifest.json",
		"/v1/packs/team/api/1.0.0/CHECKSUMS.sha256",
		"/v1/packs/team/api/1.0.0/mockly.yaml",
		"/v1/packs/team/%2e%2e/1.0.0/manifest.json",
		"/v1/packs/team/nope/index.json",
		"/v1/packs/team/api/9.9.9/manifest.json",
	} {
		if resp, _ := s.get(p, ""); resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: %s, want 404", p, resp.Status)
		}
	}
}

func TestPrivateRegistry(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	s := newServer(t, func(c *registry.Config) { c.Private = true })
	ref := s.ref("team/api:1.0.0")
	if _, _, err := s.client(adminToken).Publish(context.Background(), ref, buildPack(t, ref, "v1", "d")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/v1/packs/team/api/index.json", "/v1/packs/team/api/1.0.0/pack.tar.gz", "/v1/search?q=api"} {
		if resp, _ := s.get(p, ""); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("anonymous GET %s: %s, want 401", p, resp.Status)
		}
		if resp, _ := s.get(p, readToken); resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s with a token: %s", p, resp.Status)
		}
	}
	if _, _, err := install(t, ref, ""); err == nil || !strings.Contains(err.Error(), "requires authentication") {
		t.Fatalf("anonymous install: err = %v", err)
	}
	if _, _, err := install(t, ref, readToken); err != nil {
		t.Fatalf("install with token: %v", err)
	}
}

func TestSearch(t *testing.T) {
	s := newServer(t, nil)
	c := s.client(adminToken)
	ctx := context.Background()
	for _, p := range []struct{ ref, desc string }{
		{"team/payments:1.0.0", "Payments API"},
		{"team/payments:1.1.0", "Payments API v1.1"},
		{"team/orders:2.0.0", "Orders service"},
		{"acme/keycloak:1.0.0", "Keycloak identity mock"},
	} {
		r := s.ref(p.ref)
		if _, _, err := c.Publish(ctx, r, buildPack(t, r, "x", p.desc, "demo")); err != nil {
			t.Fatal(err)
		}
	}

	search := func(q string) registry.SearchResponse {
		t.Helper()
		resp, body := s.get("/v1/search?"+q, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("search %s: %s %s", q, resp.Status, body)
		}
		var out registry.SearchResponse
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	if got := search("q="); got.Total != 3 {
		t.Fatalf("empty query: %+v", got)
	}
	got := search("q=PAYMENTS")
	if got.Total != 1 || got.Results[0].Name != "team/payments" || got.Results[0].Latest != "1.1.0" ||
		got.Results[0].Versions != 2 || got.Results[0].Description != "Payments API v1.1" {
		t.Fatalf("payments: %+v", got)
	}
	if got := search("q=team+http"); got.Total != 2 {
		t.Fatalf("all terms must match (name + protocol): %+v", got)
	}
	if got := search("q=demo&limit=1"); got.Total != 3 || len(got.Results) != 1 {
		t.Fatalf("limit: %+v", got)
	}
	if resp, _ := s.get("/v1/search?limit=x", ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad limit: %s", resp.Status)
	}

	// offset pages through the (name-sorted) matches; total is unaffected.
	var names []string
	for offset := 0; offset < 4; offset++ {
		page := search(fmt.Sprintf("q=demo&limit=1&offset=%d", offset))
		if page.Total != 3 {
			t.Fatalf("offset %d: total = %d, want 3", offset, page.Total)
		}
		for _, r := range page.Results {
			names = append(names, r.Name)
		}
	}
	if strings.Join(names, ",") != "acme/keycloak,team/orders,team/payments" {
		t.Fatalf("paging with offset returned %v", names)
	}
	if got := search("q=demo&offset=2&limit=200"); len(got.Results) != 1 || got.Results[0].Name != "team/payments" {
		t.Fatalf("offset=2: %+v", got)
	}
	for _, bad := range []string{"offset=-1", "offset=x"} {
		if resp, _ := s.get("/v1/search?"+bad, ""); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: %s, want 400", bad, resp.Status)
		}
	}
}

// TestSearchIsServedFromMemory is the regression test for /v1/search
// re-reading every index, info and manifest from disk on each
// (unauthenticated) request.
func TestSearchIsServedFromMemory(t *testing.T) {
	s := newServer(t, nil)
	s.publish("team/api:1.0.0", "v1")
	count := func() int {
		t.Helper()
		resp, body := s.get("/v1/search?q=team", "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("search: %s", resp.Status)
		}
		var out registry.SearchResponse
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		return out.Total
	}
	if got := count(); got != 1 {
		t.Fatalf("total = %d, want 1", got)
	}
	// With the storage tree moved away, only a cached answer is possible.
	v1, hidden := filepath.Join(s.storage, "v1"), filepath.Join(s.storage, "v1.hidden")
	if err := os.Rename(v1, hidden); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != 1 {
		t.Fatalf("search re-read storage: total = %d with the storage tree hidden", got)
	}
	if err := os.Rename(hidden, v1); err != nil {
		t.Fatal(err)
	}
	// A publish invalidates the cache.
	s.publish("team/other:1.0.0", "v1")
	if got := count(); got != 2 {
		t.Fatalf("after a publish: total = %d, want 2", got)
	}
}

func TestWhoAmI(t *testing.T) {
	s := newServer(t, nil)
	id, err := s.client("").WhoAmI(context.Background(), s.host, teamToken)
	if err != nil || id.Name != "team" || strings.Join(id.Publish, ",") != "team,team-*" {
		t.Fatalf("whoami = %+v, %v", id, err)
	}
	if _, err := s.client("").WhoAmI(context.Background(), s.host, "nope"); err == nil {
		t.Fatal("an unknown token passed whoami")
	}
}

func hexSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// fileIn returns the path of a regular file, for use where a directory is
// expected.
func fileIn(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a-file")
	write(t, p, "x")
	return p
}

func TestConfigValidation(t *testing.T) {
	t.Setenv("EMPTY_TOKEN", "")
	t.Setenv("SAME_TOKEN", "same-secret")
	for name, cfg := range map[string]registry.Config{
		"no storage":     {},
		"no token value": {Storage: t.TempDir(), Tokens: []registry.TokenConfig{{Name: "a"}}},
		"both":           {Storage: t.TempDir(), Tokens: []registry.TokenConfig{{Name: "a", Env: "X", SHA256: strings.Repeat("a", 64)}}},
		"bad sha":        {Storage: t.TempDir(), Tokens: []registry.TokenConfig{{Name: "a", SHA256: "abc"}}},
		"empty env":      {Storage: t.TempDir(), Tokens: []registry.TokenConfig{{Name: "a", Env: "EMPTY_TOKEN"}}},
		"dup name":       {Storage: t.TempDir(), Tokens: []registry.TokenConfig{{Name: "a", SHA256: strings.Repeat("a", 64)}, {Name: "a", SHA256: strings.Repeat("b", 64)}}},
		"bad pattern":    {Storage: t.TempDir(), Tokens: []registry.TokenConfig{{Name: "a", SHA256: strings.Repeat("a", 64), Publish: []string{"["}}}},
		"upstream path":  {Storage: t.TempDir(), Upstream: &registry.UpstreamConfig{URL: "https://r.example/sub"}},
		"upstream proto": {Storage: t.TempDir(), Upstream: &registry.UpstreamConfig{URL: "ftp://r.example"}},
		"upstream creds": {Storage: t.TempDir(), Upstream: &registry.UpstreamConfig{URL: "https://u:p@r.example"}},
		"upstream glob":  {Storage: t.TempDir(), Upstream: &registry.UpstreamConfig{URL: "https://r.example", Namespaces: []string{"["}}},
		"upstream ttl":   {Storage: t.TempDir(), Upstream: &registry.UpstreamConfig{URL: "https://r.example", IndexTTL: -time.Second}},
		// Two names for one secret: which entry (and whose publish rights)
		// a request authenticates as would depend on their order.
		"dup digest": {Storage: t.TempDir(), Tokens: []registry.TokenConfig{
			{Name: "a", Env: "SAME_TOKEN"}, {Name: "b", SHA256: hexSHA256("same-secret"), Publish: []string{"*"}}}},
		"log format":      {Storage: t.TempDir(), LogFormat: "xml"},
		"log level":       {Storage: t.TempDir(), LogLevel: "loud"},
		"negative grace":  {Storage: t.TempDir(), ShutdownGrace: -time.Second},
		"metrics = main":  {Storage: t.TempDir(), Listen: ":5000", MetricsListen: ":5000"},
		"tls files":       {Storage: t.TempDir(), TLS: &registry.TLSConfig{CertFile: "/nonexistent.crt", KeyFile: "/nonexistent.key"}},
		"tls half":        {Storage: t.TempDir(), TLS: &registry.TLSConfig{CertFile: "/x.crt"}},
		"storage is file": {Storage: fileIn(t)},
	} {
		srv, err := registry.New(cfg, nil)
		if err == nil {
			srv.Close()
			t.Errorf("%s: config accepted", name)
		}
	}

	p := filepath.Join(t.TempDir(), "registry.yaml")
	write(t, p, "storage: /x\nunknown_key: 1\n")
	if _, err := registry.LoadConfig(p); err == nil {
		t.Error("unknown key accepted")
	}
}

func TestSHA256Token(t *testing.T) {
	// sha256("hello")
	s := newServer(t, func(c *registry.Config) {
		c.Tokens = []registry.TokenConfig{{Name: "h", SHA256: "2CF24DBA5FB0A30E26E83B2AC5B9E29E1B161E5C1FA7425E73043362938B9824", Publish: []string{"*"}}}
	})
	if id, err := s.client("").WhoAmI(context.Background(), s.host, "hello"); err != nil || id.Name != "h" {
		t.Fatalf("whoami = %+v, %v", id, err)
	}
}

// close stops the server and releases its storage directory, so another
// server can be started on it.
func (s *testServer) close() {
	s.ts.Close()
	s.srv.Close()
}

// tarGz builds a gzipped tarball of the given regular files, in order.
func tarGz(t *testing.T, files [][2]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f[0], Mode: 0o644, Size: int64(len(f[1])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// packWithMetadata is a structurally valid pack whose bundled manifest.json
// and info.json are exactly the given documents.
func packWithMetadata(t *testing.T, manifestJSON, infoJSON string) []byte {
	t.Helper()
	const entrypoint = "protocols: {}\n"
	return tarGz(t, [][2]string{
		{"manifest.json", manifestJSON},
		{"info.json", infoJSON},
		{"CHECKSUMS.sha256", hexSHA256(entrypoint) + "  mockly.yaml\n"},
		{"mockly.yaml", entrypoint},
	})
}

// TestPublishEnforcesMetadataSizeLimitsEndToEnd: a pack whose manifest.json
// or info.json is larger than any client will read is refused with 400, and
// the refusal doesn't burn the (immutable) tag.
func TestPublishEnforcesMetadataSizeLimitsEndToEnd(t *testing.T) {
	s := newServer(t, nil)
	const (
		okManifest = `{"schema_version":1,"name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{}}`
		okInfo     = `{"schema_version":1,"name":"team/api","tag":"1.0.0"}`
	)
	bigManifest := `{"schema_version":1,"name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{"http":[{"port":8080,"paths":["/` +
		strings.Repeat("p", 300<<10) + `"]}]}}`
	bigInfo := `{"schema_version":1,"name":"team/api","tag":"1.0.0","description":"` + strings.Repeat("d", 4<<20) + `"}`

	put := func(tarball []byte) (*http.Response, []byte) {
		return s.do(http.MethodPut, "/v1/packs/team/api/1.0.0", bytes.NewReader(tarball), map[string]string{"Authorization": "Bearer " + adminToken})
	}
	for name, tarball := range map[string][]byte{
		"manifest.json": packWithMetadata(t, bigManifest, okInfo),
		"info.json":     packWithMetadata(t, okManifest, bigInfo),
	} {
		resp, body := put(tarball)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("oversized %s: %s, want 400", name, resp.Status)
		}
		if msg := errorBody(t, resp, body); !strings.Contains(msg, name) || !strings.Contains(msg, "limit") {
			t.Fatalf("oversized %s: error %q doesn't name the file and the limit", name, msg)
		}
		if resp, _ := s.get("/v1/packs/team/api/index.json", ""); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("oversized %s: the rejected publish created the pack (%s)", name, resp.Status)
		}
	}
	// The tag is still free.
	if resp, body := put(packWithMetadata(t, okManifest, okInfo)); resp.StatusCode != http.StatusCreated {
		t.Fatalf("publishing 1.0.0 after the rejections: %s %s", resp.Status, body)
	}
	if resp, _ := s.get("/v1/packs/team/api/1.0.0/manifest.json", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest after publish: %s", resp.Status)
	}
	if entries, _ := os.ReadDir(filepath.Join(s.storage, "_staging")); len(entries) != 0 {
		t.Fatalf("uploads left in staging: %v", entries)
	}
}

// TestReadPathServesOnlyCompleteVersions is the regression test for the read
// path serving whatever happened to be on disk under a tag: a version is
// served only once its directory is in place with all three files, and never
// out of a staging directory.
func TestReadPathServesOnlyCompleteVersions(t *testing.T) {
	s := newServer(t, nil)
	s.publish("team/api:1.0.0", "v1")
	packDir := filepath.Join(s.storage, "v1", "packs", "team", "api")
	copyVersion := func(to string, files ...string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(packDir, to), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			data, err := os.ReadFile(filepath.Join(packDir, "1.0.0", f))
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(packDir, to, f), string(data))
		}
	}
	// A publish caught mid-way: its staging directory, fully populated.
	copyVersion(".2.0.0.tmp-123456", "manifest.json", "info.json", "pack.tar.gz")
	// A version directory missing files (storage damaged, or written by a
	// version of the server that didn't rename directories into place).
	copyVersion("3.0.0", "pack.tar.gz")

	for _, p := range []string{
		"/v1/packs/team/api/.2.0.0.tmp-123456/manifest.json",
		"/v1/packs/team/api/.2.0.0.tmp-123456/pack.tar.gz",
		"/v1/packs/team/api/3.0.0/pack.tar.gz",
		"/v1/packs/team/api/3.0.0/manifest.json",
		"/v1/packs/.team/api/index.json",
		"/v1/packs/team/.api/index.json",
		"/v1/packs/team/.api/1.0.0/manifest.json",
	} {
		resp, body := s.get(p, "")
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: %s, want 404", p, resp.Status)
		}
		errorBody(t, resp, body)
	}
	if resp, _ := s.get("/v1/packs/team/api/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusOK {
		t.Errorf("the complete version: %s", resp.Status)
	}
}

// TestNothingIsWrittenOutsideStorage runs publish and fetch with TMPDIR
// pointing nowhere writable, as in a container with a read-only root
// filesystem: uploads must be staged inside the storage directory.
func TestNothingIsWrittenOutsideStorage(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	s := newServer(t, nil)
	ref := s.ref("team/api:1.0.0")
	tarball := buildPack(t, ref, "v1", "d")

	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "does", "not", "exist"))
	if _, err := os.CreateTemp("", "probe"); err == nil {
		t.Skip("TMPDIR is not what os.TempDir uses on this platform")
	}
	if _, created, err := s.client(adminToken).Publish(context.Background(), ref, tarball); err != nil || !created {
		t.Fatalf("publish with no usable TMPDIR: created=%v err=%v", created, err)
	}
	if _, _, err := install(t, ref, ""); err != nil {
		t.Fatalf("fetch with no usable TMPDIR: %v", err)
	}
	if resp, _ := s.get("/v1/search?q=api", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("search: %s", resp.Status)
	}
	if entries, _ := os.ReadDir(filepath.Join(s.storage, "_staging")); len(entries) != 0 {
		t.Fatalf("uploads left in staging: %v", entries)
	}
}

// TestStorageLockExcludesASecondServer is the regression test for two
// registry processes on one storage directory silently corrupting index.json.
func TestStorageLockExcludesASecondServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the storage lock is advisory-only on Windows")
	}
	s := newServer(t, nil)
	_, err := registry.New(registry.Config{Storage: s.storage}, nil)
	if err == nil || !strings.Contains(err.Error(), "in use by another registry process") {
		t.Fatalf("second server on the same storage: err = %v", err)
	}
	// Released on shutdown; and whatever a previous run left in staging is
	// cleared by the next one.
	write(t, filepath.Join(s.storage, "_staging", "upload-leftover"), "partial")
	s.close()
	second, err := registry.New(registry.Config{Storage: s.storage}, nil)
	if err != nil {
		t.Fatalf("server on released storage: %v", err)
	}
	defer second.Close()
	if entries, _ := os.ReadDir(filepath.Join(s.storage, "_staging")); len(entries) != 0 {
		t.Fatalf("stale staging files survived a restart: %v", entries)
	}
}

func TestStartupFailsFastOnUnwritableStorage(t *testing.T) {
	skipIfRoot(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755) //nolint:errcheck
	_, err := registry.New(registry.Config{Storage: dir}, nil)
	if err == nil || !strings.Contains(err.Error(), "not writable") || !strings.Contains(err.Error(), dir) {
		t.Fatalf("unwritable storage: err = %v, want one saying %s is not writable", err, dir)
	}
}

func TestRouteErrorsUseTheJSONErrorShape(t *testing.T) {
	s := newServer(t, nil)
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/nope", http.StatusNotFound},
		{http.MethodGet, "/", http.StatusNotFound},
		{http.MethodGet, "/v1/packs/team", http.StatusNotFound},
		{http.MethodPost, "/v1/search", http.StatusMethodNotAllowed},
		{http.MethodDelete, "/v1/packs/team/api/1.0.0", http.StatusMethodNotAllowed},
		{http.MethodPut, "/healthz", http.StatusMethodNotAllowed},
	} {
		resp, body := s.do(tc.method, tc.path, nil, nil)
		if resp.StatusCode != tc.status {
			t.Errorf("%s %s: %s, want %d", tc.method, tc.path, resp.Status, tc.status)
			continue
		}
		errorBody(t, resp, body)
		if tc.status == http.StatusMethodNotAllowed && resp.Header.Get("Allow") == "" {
			t.Errorf("%s %s: 405 without an Allow header", tc.method, tc.path)
		}
	}
}

func TestBearerSchemeIsCaseInsensitive(t *testing.T) {
	s := newServer(t, nil)
	for _, header := range []string{"Bearer " + teamToken, "bearer " + teamToken, "BEARER " + teamToken, "Bearer   " + teamToken + " "} {
		resp, body := s.do(http.MethodGet, "/v1/auth/whoami", nil, map[string]string{"Authorization": header})
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"team"`) {
			t.Errorf("Authorization %q: %s %s", header, resp.Status, body)
		}
	}
	for _, header := range []string{"", "Basic " + teamToken, teamToken, "Bearer", "Bearer wrong"} {
		resp, _ := s.do(http.MethodGet, "/v1/auth/whoami", nil, map[string]string{"Authorization": header})
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") == "" {
			t.Errorf("Authorization %q: %s, want 401 with a challenge", header, resp.Status)
		}
	}
}

// TestPublishAnswersEveryReaderRejectionWith400: the stricter readers from
// the registry client (exact-case, unique keys; bounded depth, counts and
// strings; info.json at most 2 MiB; ASCII file names; one spelling per
// version) refuse an upload as an invalid pack — 400 with the reader's own
// message, never a 500 — and leave the tag free.
func TestPublishAnswersEveryReaderRejectionWith400(t *testing.T) {
	s := newServer(t, nil)
	const (
		okManifest = `{"schema_version":1,"name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{}}`
		okInfo     = `{"schema_version":1,"name":"team/api","tag":"1.0.0"}`
		entrypoint = "protocols: {}\n"
	)
	withFile := func(name, content string) []byte {
		return tarGz(t, [][2]string{
			{"manifest.json", okManifest},
			{"info.json", okInfo},
			{"CHECKSUMS.sha256", hexSHA256(entrypoint) + "  mockly.yaml\n" + hexSHA256(content) + "  " + name + "\n"},
			{"mockly.yaml", entrypoint},
			{name, content},
		})
	}
	tags := make([]string, 65)
	for i := range tags {
		tags[i] = fmt.Sprintf("%q", fmt.Sprint("t", i))
	}
	for _, tc := range []struct {
		name, tag string
		tarball   []byte
		want      string
	}{
		{"duplicate key", "1.0.0", packWithMetadata(t, `{"schema_version":1,"name":"team/api","name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{}}`, okInfo), "more than once"},
		{"case twin key", "1.0.0", packWithMetadata(t, okManifest, `{"schema_version":1,"name":"team/api","Name":"x","tag":"1.0.0"}`), "info.json"},
		{"nested too deep", "1.0.0", packWithMetadata(t, okManifest, `{"schema_version":1,"name":"team/api","tag":"1.0.0","x":`+strings.Repeat("[", 40)+strings.Repeat("]", 40)+`}`), "nested more than 16 levels deep"},
		{"too many tags", "1.0.0", packWithMetadata(t, okManifest, `{"schema_version":1,"name":"team/api","tag":"1.0.0","tags":[`+strings.Join(tags, ",")+`]}`), "tags has too many entries"},
		{"info.json over 2 MiB", "1.0.0", packWithMetadata(t, okManifest, `{"schema_version":1,"name":"team/api","tag":"1.0.0","description":"`+strings.Repeat("d", 3<<20)+`"}`), "info.json"},
		{"non-ASCII file name", "1.0.0", withFile("bodies/café.json", "{}"), "caf"},
		{"build metadata", "1.0.0+build.1", packWithMetadata(t, okManifest, okInfo), "build metadata"},
		{"leading zero", "01.0.0", packWithMetadata(t, okManifest, okInfo), "01.0.0"},
		{"ten digits", "1234567890.0.0", packWithMetadata(t, okManifest, okInfo), "1234567890.0.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := s.do(http.MethodPut, "/v1/packs/team/api/"+url.PathEscape(tc.tag), bytes.NewReader(tc.tarball), map[string]string{"Authorization": "Bearer " + adminToken})
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("%s, want 400 (body %.300s)", resp.Status, body)
			}
			if msg := errorBody(t, resp, body); !strings.Contains(msg, tc.want) {
				t.Fatalf("error %q does not carry the reader's message (%q)", msg, tc.want)
			}
		})
	}
	if resp, body := s.do(http.MethodPut, "/v1/packs/team/api/1.0.0", bytes.NewReader(packWithMetadata(t, okManifest, okInfo)), map[string]string{"Authorization": "Bearer " + adminToken}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("publishing 1.0.0 after the rejections: %s %s", resp.Status, body)
	}
}
