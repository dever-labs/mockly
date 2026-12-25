package registry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

const (
	adminToken = "admin-secret"
	teamToken  = "team-secret"
	readToken  = "read-secret"
)

func TestMain(m *testing.M) {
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
	t.Setenv("TEST_ADMIN_TOKEN", adminToken)
	t.Setenv("TEST_TEAM_TOKEN", teamToken)
	t.Setenv("TEST_READ_TOKEN", readToken)
	cfg := registry.Config{
		Storage: t.TempDir(),
		Tokens: []registry.TokenConfig{
			{Name: "admin", Env: "TEST_ADMIN_TOKEN", Publish: []string{"*"}},
			{Name: "team", Env: "TEST_TEAM_TOKEN", Publish: []string{"team", "team-*"}},
			{Name: "reader", Env: "TEST_READ_TOKEN"},
		},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	srv, err := registry.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	u, _ := url.Parse(ts.URL)
	return &testServer{t: t, srv: srv, ts: ts, host: u.Host, storage: cfg.Storage}
}

// client talks to this server with the given token ("" = anonymous).
func (s *testServer) client(token string) *pack.Client {
	c := pack.NewClient()
	c.Token = func(context.Context, string) (string, error) { return token, nil }
	return c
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

func TestConfigValidation(t *testing.T) {
	t.Setenv("EMPTY_TOKEN", "")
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
	} {
		if _, err := registry.New(cfg, nil); err == nil {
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
