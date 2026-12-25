package registry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

func TestMirrorPullsVerifiesAndServesOffline(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	up := newServer(t, nil)
	ctx := context.Background()
	v1 := up.ref("team/api:1.0.0")
	if _, _, err := up.client(adminToken).Publish(ctx, v1, buildPack(t, v1, "v1", "d")); err != nil {
		t.Fatal(err)
	}

	mirror := mirrorOf(t, up.ts.URL, nil)

	// A client lock made against the upstream verifies against the mirror:
	// the mirror serves the upstream's bytes unchanged.
	_, upLock, err := install(t, up.ref("team/api:^1.0.0"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir()) // cold client cache
	_, mLock, err := install(t, mirror.ref("team/api:^1.0.0"), "")
	if err != nil {
		t.Fatal(err)
	}
	if mLock.Packs[0].Integrity != upLock.Packs[0].Integrity || mLock.Packs[0].ManifestIntegrity != upLock.Packs[0].ManifestIntegrity {
		t.Fatalf("mirror digests differ from upstream:\n%+v\n%+v", mLock.Packs[0], upLock.Packs[0])
	}
	for _, f := range []string{"manifest.json", "info.json", "pack.tar.gz"} {
		a, _ := os.ReadFile(filepath.Join(up.storage, "v1/packs/team/api/1.0.0", f))
		b, err := os.ReadFile(filepath.Join(mirror.storage, "v1/packs/team/api/1.0.0", f))
		if err != nil || !bytes.Equal(a, b) {
			t.Fatalf("mirror's stored %s differs from upstream (err %v)", f, err)
		}
	}

	// New upstream versions show up in the mirror's index without being pulled.
	v2 := up.ref("team/api:1.1.0")
	if _, _, err := up.client(adminToken).Publish(ctx, v2, buildPack(t, v2, "v2", "d")); err != nil {
		t.Fatal(err)
	}
	if tags := mirrorTags(t, mirror); strings.Join(tags, ",") != "1.0.0,1.1.0" {
		t.Fatalf("mirror index tags = %v", tags)
	}

	// Upstream gone: what was pulled is still served, the index falls back to
	// the cached upstream copy, and an unpulled version is a 502, not a 404.
	up.ts.Close()
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	if _, _, err := install(t, mirror.ref("team/api:1.0.0"), ""); err != nil {
		t.Fatalf("offline install of a mirrored version: %v", err)
	}
	if tags := mirrorTags(t, mirror); strings.Join(tags, ",") != "1.0.0,1.1.0" {
		t.Fatalf("offline mirror index tags = %v", tags)
	}
	if resp, _ := mirror.get("/v1/packs/team/api/1.1.0/manifest.json", ""); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("unpulled version with upstream down: %s, want 502", resp.Status)
	}
}

func TestMirrorLocalPublishesAndMissingPacks(t *testing.T) {
	up := newServer(t, nil)
	mirror := mirrorOf(t, up.ts.URL, nil)
	ctx := context.Background()

	// An internal pack published straight to the mirror is served from it.
	r := mirror.ref("internal/api:1.0.0")
	if _, _, err := mirror.client(adminToken).Publish(ctx, r, buildPack(t, r, "x", "d")); err != nil {
		t.Fatal(err)
	}
	if resp, _ := mirror.get("/v1/packs/internal/api/index.json", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("local pack index: %s", resp.Status)
	}
	for _, p := range []string{"/v1/packs/team/nope/index.json", "/v1/packs/team/nope/1.0.0/manifest.json"} {
		if resp, _ := mirror.get(p, ""); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s: %s, want 404", p, resp.Status)
		}
	}
}

func TestMirrorRejectsTamperedUpstream(t *testing.T) {
	up := newServer(t, nil)
	ref := up.ref("team/api:1.0.0")
	if _, _, err := up.client(adminToken).Publish(context.Background(), ref, buildPack(t, ref, "v1", "d")); err != nil {
		t.Fatal(err)
	}
	// Serve a different (but valid) tarball than the manifest's digest names.
	evil := buildPack(t, ref, "evil", "d")
	tamper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pack.tar.gz") {
			_, _ = w.Write(evil)
			return
		}
		up.ts.Config.Handler.ServeHTTP(w, r)
	}))
	defer tamper.Close()

	mirror := mirrorOf(t, tamper.URL, nil)
	if resp, _ := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("tampered pull: %s, want 502", resp.Status)
	}
	if _, err := os.Stat(filepath.Join(mirror.storage, "v1", "packs", "team", "api", "1.0.0")); !os.IsNotExist(err) {
		t.Fatalf("tampered pack was stored: %v", err)
	}
}

func mirrorTags(t *testing.T, s *testServer) []string {
	t.Helper()
	resp, body := s.get("/v1/packs/team/api/index.json", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mirror index: %s", resp.Status)
	}
	var ix pack.Index
	if err := json.Unmarshal(body, &ix); err != nil {
		t.Fatal(err)
	}
	return ix.Tags()
}

// mirrorOf starts a mirror of the registry at upstreamURL. Upstream index
// lookups aren't reused between requests unless mutate sets an IndexTTL.
func mirrorOf(t *testing.T, upstreamURL string, mutate func(*registry.Config)) *testServer {
	t.Helper()
	return newServer(t, func(c *registry.Config) {
		c.Upstream = &registry.UpstreamConfig{URL: upstreamURL, IndexTTL: time.Nanosecond}
		if mutate != nil {
			mutate(c)
		}
	})
}

// recordingUpstream fronts an upstream registry, recording every request it
// receives, optionally slowing tarball downloads, and able to play dead.
type recordingUpstream struct {
	ts           *httptest.Server
	down         atomic.Bool
	tarballDelay time.Duration
	// override, if set, gets every request first and reports whether it
	// answered it.
	override atomic.Pointer[func(http.ResponseWriter, *http.Request) bool]
	// tarballs is the number of tarball requests in progress, and
	// maxTarballs the most there were at once.
	tarballs, maxTarballs atomic.Int32

	mu    sync.Mutex
	paths []string
	auth  []string
}

func recordUpstream(t *testing.T, up *testServer) *recordingUpstream {
	t.Helper()
	r := &recordingUpstream{}
	r.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.paths = append(r.paths, req.URL.Path)
		r.auth = append(r.auth, req.Header.Get("Authorization"))
		r.mu.Unlock()
		if r.down.Load() {
			http.Error(w, "upstream is down", http.StatusServiceUnavailable)
			return
		}
		if fn := r.override.Load(); fn != nil && (*fn)(w, req) {
			return
		}
		if strings.HasSuffix(req.URL.Path, "/pack.tar.gz") {
			n := r.tarballs.Add(1)
			defer r.tarballs.Add(-1)
			for {
				seen := r.maxTarballs.Load()
				if n <= seen || r.maxTarballs.CompareAndSwap(seen, n) {
					break
				}
			}
			time.Sleep(r.tarballDelay)
		}
		up.ts.Config.Handler.ServeHTTP(w, req)
	}))
	t.Cleanup(r.ts.Close)
	return r
}

// handle installs fn as the override.
func (r *recordingUpstream) handle(fn func(http.ResponseWriter, *http.Request) bool) {
	r.override.Store(&fn)
}

// count returns how many recorded request paths contain substr.
func (r *recordingUpstream) count(substr string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, p := range r.paths {
		if strings.Contains(p, substr) {
			n++
		}
	}
	return n
}

func indexTags(t *testing.T, s *testServer, name string) []string {
	t.Helper()
	resp, body := s.get("/v1/packs/"+name+"/index.json", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("index of %s: %s %s", name, resp.Status, body)
	}
	var ix pack.Index
	if err := json.Unmarshal(body, &ix); err != nil {
		t.Fatal(err)
	}
	return ix.Tags()
}

// TestMirrorNeverMixesUpstreamIntoLocalPacks is the regression test for
// dependency confusion through the mirror: anyone able to publish
// internal/api:99.0.0 upstream used to shadow the internal pack of that name
// for every client resolving latest or a range, and every index request for
// an internal name was forwarded upstream.
func TestMirrorNeverMixesUpstreamIntoLocalPacks(t *testing.T) {
	up := newServer(t, nil)
	rec := recordUpstream(t, up)
	mirror := mirrorOf(t, rec.ts.URL, nil)

	mirror.publish("internal/api:1.0.0", "ours")
	// The attacker's move: the same name, a higher version, on the upstream.
	up.publish("internal/api:99.0.0", "theirs")
	asked := rec.count("/internal/api/") // the one lookup the publish itself made

	if tags := indexTags(t, mirror, "internal/api"); strings.Join(tags, ",") != "1.0.0" {
		t.Fatalf("mirror index of a local pack = %v, want only the locally published 1.0.0", tags)
	}
	for _, f := range []string{"manifest.json", "info.json", "pack.tar.gz"} {
		if resp, _ := mirror.get("/v1/packs/internal/api/99.0.0/"+f, ""); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET upstream-only version of a local pack (%s): %s, want 404", f, resp.Status)
		}
	}
	if _, err := os.Stat(filepath.Join(mirror.storage, "v1", "packs", "internal", "api", "99.0.0")); !os.IsNotExist(err) {
		t.Fatalf("the upstream's version was pulled into a local pack: %v", err)
	}
	if got := rec.count("/internal/api/"); got != asked {
		t.Fatalf("a local pack's name was forwarded upstream %d more time(s)", got-asked)
	}
	// The bytes served are the local ones.
	_, body := mirror.get("/v1/packs/internal/api/1.0.0/pack.tar.gz", "")
	disk, _ := os.ReadFile(filepath.Join(mirror.storage, "v1", "packs", "internal", "api", "1.0.0", "pack.tar.gz"))
	if len(body) == 0 || !bytes.Equal(body, disk) {
		t.Fatal("local version not served from local storage")
	}
}

// TestMirrorNamespaceAllowList: with upstream.namespaces set, nothing outside
// it is ever looked up upstream — not on read, not on publish.
func TestMirrorNamespaceAllowList(t *testing.T) {
	up := newServer(t, nil)
	up.publish("team/api:1.0.0", "v1")
	up.publish("vendor-x/sdk:1.0.0", "v1")
	up.publish("internal/secret:1.0.0", "squatted")
	rec := recordUpstream(t, up)
	mirror := mirrorOf(t, rec.ts.URL, func(c *registry.Config) {
		c.Upstream.Namespaces = []string{"team", "vendor-*"}
	})

	for _, p := range []string{"/v1/packs/internal/secret/index.json", "/v1/packs/internal/secret/1.0.0/manifest.json", "/v1/packs/other/x/index.json"} {
		if resp, _ := mirror.get(p, ""); resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: %s, want 404", p, resp.Status)
		}
	}
	// Publishing there needs no upstream either — and isn't blocked by the
	// squatter.
	mirror.publish("internal/secret:1.0.0", "ours")
	if n := rec.count("/internal/") + rec.count("/other/"); n != 0 {
		t.Fatalf("%d request(s) for namespaces outside the allow-list reached the upstream: %v", n, rec.paths)
	}

	for _, name := range []string{"team/api", "vendor-x/sdk"} {
		if resp, _ := mirror.get("/v1/packs/"+name+"/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusOK {
			t.Errorf("allow-listed %s: %s", name, resp.Status)
		}
	}
}

// TestMirrorTreatsUnmarkedStorageAsLocal: storage written before origin
// markers existed has none, and a pack without one is local — the safe
// reading, since it is then never merged with the upstream.
func TestMirrorTreatsUnmarkedStorageAsLocal(t *testing.T) {
	up := newServer(t, nil)
	up.publish("team/api:1.0.0", "theirs")
	up.publish("team/api:9.0.0", "theirs")
	rec := recordUpstream(t, up)

	// Pre-existing storage: a pack, and nothing else.
	storage := t.TempDir()
	ref, err := pack.ParseReference("reg.example/team/api:1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (pack.Layout{Root: storage}).Publish(ref, buildPack(t, ref, "ours", "d"), time.Now()); err != nil {
		t.Fatal(err)
	}
	mirror := mirrorOf(t, rec.ts.URL, func(c *registry.Config) { c.Storage = storage })

	if tags := indexTags(t, mirror, "team/api"); strings.Join(tags, ",") != "1.0.0" {
		t.Fatalf("index = %v, want only what storage held", tags)
	}
	if resp, _ := mirror.get("/v1/packs/team/api/9.0.0/manifest.json", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("upstream-only version: %s, want 404", resp.Status)
	}
	if n := rec.count("/team/api/"); n != 0 {
		t.Fatalf("the upstream was asked about an unmarked stored pack %d time(s)", n)
	}
}

// TestPublishToAMirrorCannotTakeOverAnUpstreamPack is the regression test
// for a publish of team/api:1.0.0 to a mirror succeeding although the
// upstream has that version with other bytes — after which the mirror
// served the local bytes forever.
func TestPublishToAMirrorCannotTakeOverAnUpstreamPack(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	up := newServer(t, nil)
	upRef := up.publish("team/api:1.0.0", "upstream bytes")
	rec := recordUpstream(t, up)
	mirror := mirrorOf(t, rec.ts.URL, nil)
	ctx := context.Background()
	c := mirror.client(adminToken)

	refused := func(refStr, body string) {
		t.Helper()
		ref := mirror.ref(refStr)
		_, _, err := c.Publish(ctx, ref, buildPack(t, ref, body, "d"))
		if !errors.Is(err, pack.ErrVersionExists) || !strings.Contains(err.Error(), "upstream") {
			t.Fatalf("publish %s to the mirror: err = %v, want a 409 explaining it is an upstream pack", refStr, err)
		}
		if strings.Contains(err.Error(), rec.ts.URL) {
			t.Fatalf("the refusal leaks the upstream URL: %v", err)
		}
	}
	// Before the mirror has ever seen the pack: the same version with other
	// bytes, and a version the upstream doesn't have.
	refused("team/api:1.0.0", "local bytes")
	refused("team/api:2.0.0", "local bytes")
	if _, err := os.Stat(filepath.Join(mirror.storage, "v1", "packs", "team", "api")); !os.IsNotExist(err) {
		t.Fatalf("a refused publish stored something: %v", err)
	}

	// What the mirror then serves is the upstream's.
	_, mirrored := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", "")
	_, original := up.get("/v1/packs/team/api/1.0.0/pack.tar.gz", "")
	if len(mirrored) == 0 || !bytes.Equal(mirrored, original) {
		t.Fatal("the mirror doesn't serve the upstream's bytes for an upstream pack")
	}
	if _, err := os.Stat(filepath.Join(mirror.storage, "_upstream", "v1", "packs", "team", "api", "origin.json")); err != nil {
		t.Fatalf("no origin marker for a mirrored pack: %v", err)
	}
	// Still refused once mirrored — even identical bytes: the name is the
	// upstream's.
	refused("team/api:1.0.1", "local bytes")
	if _, _, err := c.Publish(ctx, mirror.ref("team/api:1.0.0"), buildPack(t, upRef, "upstream bytes", "d")); !errors.Is(err, pack.ErrVersionExists) {
		t.Fatalf("re-publishing a mirrored version: err = %v", err)
	}

	// A name only this registry has publishes normally.
	mirror.publish("internal/api:1.0.0", "ours")

	// Upstream unreachable: a new name can't be shown not to be an upstream
	// pack, so it is refused (503) rather than guessed at...
	rec.down.Store(true)
	newRef := mirror.ref("internal/new:1.0.0")
	_, _, err := c.Publish(ctx, newRef, buildPack(t, newRef, "x", "d"))
	var se *pack.StatusError
	if !errors.As(err, &se) || se.Status != http.StatusServiceUnavailable {
		t.Fatalf("publishing a new name with the upstream down: err = %v, want 503", err)
	}
	if strings.Contains(err.Error(), rec.ts.URL) {
		t.Fatalf("the 503 leaks the upstream URL: %v", err)
	}
	// ...while a local pack needs no upstream at all, and an upstream pack
	// is refused from the marker alone.
	mirror.publish("internal/api:1.1.0", "ours")
	refused("team/api:3.0.0", "local bytes")

	// The boundary outlives the mirror configuration: the same storage
	// served without an upstream still refuses the upstream's names.
	mirror.close()
	standalone := newServer(t, func(c *registry.Config) { c.Storage = mirror.storage })
	ref := standalone.ref("team/api:4.0.0")
	if _, _, err := standalone.client(adminToken).Publish(ctx, ref, buildPack(t, ref, "x", "d")); !errors.Is(err, pack.ErrVersionExists) {
		t.Fatalf("publishing to a mirrored name on formerly-mirror storage: err = %v, want 409", err)
	}
	standalone.publish("internal/api:1.2.0", "ours")
}

// TestConcurrentMirrorPullsAreDeduplicated is the regression test for N
// concurrent anonymous GETs of an uncached version each downloading (and
// buffering) the whole tarball from the upstream.
func TestConcurrentMirrorPullsAreDeduplicated(t *testing.T) {
	up := newServer(t, nil)
	up.publish("team/api:1.0.0", "v1")
	rec := recordUpstream(t, up)
	rec.tarballDelay = 150 * time.Millisecond
	mirror := mirrorOf(t, rec.ts.URL, func(c *registry.Config) { c.Upstream.IndexTTL = time.Hour })

	const n = 24
	var wg sync.WaitGroup
	statuses := make([]int, n)
	sizes := make([]int, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			file := []string{"pack.tar.gz", "manifest.json", "info.json"}[i%3]
			resp, body := mirror.get("/v1/packs/team/api/1.0.0/"+file, "")
			statuses[i], sizes[i] = resp.StatusCode, len(body)
		}()
	}
	wg.Wait()
	for i, st := range statuses {
		if st != http.StatusOK || sizes[i] == 0 {
			t.Fatalf("request %d: status %d, %d bytes", i, st, sizes[i])
		}
	}
	for _, file := range []string{"pack.tar.gz", "manifest.json", "info.json", "index.json"} {
		if got := rec.count("/team/api/" + file); file == "index.json" && got != 1 {
			t.Errorf("upstream index.json fetched %d times for %d concurrent requests, want 1", got, n)
		} else if got := rec.count("/1.0.0/" + file); file != "index.json" && got != 1 {
			t.Errorf("upstream %s fetched %d times for %d concurrent requests, want 1", file, got, n)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(mirror.storage, "_staging")); len(entries) != 0 {
		t.Fatalf("downloads left in staging: %v", entries)
	}

	// The upstream index is reused for index_ttl instead of being fetched
	// again for every request.
	for range 10 {
		if tags := indexTags(t, mirror, "team/api"); strings.Join(tags, ",") != "1.0.0" {
			t.Fatalf("tags = %v", tags)
		}
		if resp, _ := mirror.get("/v1/packs/team/unknown/index.json", ""); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("unknown pack: %s", resp.Status)
		}
	}
	if got := rec.count("/team/api/index.json"); got != 1 {
		t.Errorf("upstream index.json fetched %d times within index_ttl, want 1", got)
	}
	if got := rec.count("/team/unknown/index.json"); got != 1 {
		t.Errorf("upstream asked %d times about a pack it doesn't have within index_ttl, want 1", got)
	}
}

// TestMirrorPullWorksWithoutAUsableTMPDIR: the pull-through path stages its
// download inside the storage directory too.
func TestMirrorPullWorksWithoutAUsableTMPDIR(t *testing.T) {
	up := newServer(t, nil)
	up.publish("team/api:1.0.0", "v1")
	mirror := mirrorOf(t, up.ts.URL, nil)

	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "does", "not", "exist"))
	if _, err := os.CreateTemp("", "probe"); err == nil {
		t.Skip("TMPDIR is not what os.TempDir uses on this platform")
	}
	if resp, body := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("mirror pull with no usable TMPDIR: %s %s", resp.Status, body)
	}
}

// TestMirrorErrorsDontLeakTheUpstream is the regression test for mirror 502
// bodies exposing the upstream URL and reusing client hint text with an
// empty host ("run `mockly auth login `").
func TestMirrorErrorsDontLeakTheUpstream(t *testing.T) {
	up := newServer(t, func(c *registry.Config) { c.Private = true }) // answers the mirror 401
	up.publish("team/api:1.0.0", "v1")
	rec := recordUpstream(t, up)
	var logs syncBuffer
	mirror := newServerLogging(t, func(c *registry.Config) {
		c.Upstream = &registry.UpstreamConfig{URL: rec.ts.URL, IndexTTL: time.Nanosecond}
	}, &logs)

	for _, p := range []string{"/v1/packs/team/api/index.json", "/v1/packs/team/api/1.0.0/manifest.json", "/v1/packs/team/api/1.0.0/pack.tar.gz"} {
		resp, body := mirror.get(p, "")
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("GET %s: %s, want 502", p, resp.Status)
		}
		msg := errorBody(t, resp, body)
		for _, leak := range []string{rec.ts.URL, strings.TrimPrefix(rec.ts.URL, "http://"), "mockly auth login", "MOCKLY_REGISTRY_TOKEN", "401"} {
			if strings.Contains(msg, leak) {
				t.Errorf("GET %s: error %q leaks %q", p, msg, leak)
			}
		}
	}
	// The detail is in the server's log instead.
	if out := logs.String(); !strings.Contains(out, rec.ts.URL) || !strings.Contains(out, "401") {
		t.Errorf("server log lacks the upstream failure detail:\n%s", out)
	}
}

// TestMirrorUpstreamToken covers upstream.token_env: the token reaches the
// upstream, and the configurations that would leak it are refused.
func TestMirrorUpstreamToken(t *testing.T) {
	up := newServer(t, func(c *registry.Config) { c.Private = true })
	up.publish("team/api:1.0.0", "v1")
	rec := recordUpstream(t, up)
	t.Setenv("TEST_UPSTREAM_TOKEN", readToken)
	t.Setenv("TEST_EMPTY_UPSTREAM_TOKEN", "")

	for name, up := range map[string]registry.UpstreamConfig{
		"remote plain http":       {URL: "http://registry.example", TokenEnv: "TEST_UPSTREAM_TOKEN", AllowAnonymousProxy: true},
		"anonymous proxy":         {URL: rec.ts.URL, TokenEnv: "TEST_UPSTREAM_TOKEN"},
		"anonymous proxy (https)": {URL: "https://registry.example", TokenEnv: "TEST_UPSTREAM_TOKEN"},
		"empty env var":           {URL: rec.ts.URL, TokenEnv: "TEST_EMPTY_UPSTREAM_TOKEN", AllowAnonymousProxy: true},
	} {
		srv, err := registry.New(registry.Config{Storage: t.TempDir(), Upstream: &up}, nil)
		if err == nil {
			srv.Close()
			t.Errorf("%s: config accepted", name)
		}
	}

	// Private mirror: its own readers need a token; the upstream gets the
	// configured one, never the reader's.
	private := mirrorOf(t, rec.ts.URL, func(c *registry.Config) {
		c.Private = true
		c.Upstream.TokenEnv = "TEST_UPSTREAM_TOKEN"
	})
	if resp, _ := private.get("/v1/packs/team/api/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous read of a private mirror: %s, want 401", resp.Status)
	}
	if resp, body := private.get("/v1/packs/team/api/1.0.0/pack.tar.gz", teamToken); resp.StatusCode != http.StatusOK {
		t.Fatalf("pull through a private mirror: %s %s", resp.Status, body)
	}
	rec.mu.Lock()
	for i, a := range rec.auth {
		if a != "Bearer "+readToken {
			t.Errorf("upstream request %s carried Authorization %q, want the upstream token", rec.paths[i], a)
		}
	}
	if len(rec.auth) == 0 {
		t.Error("no upstream requests were made")
	}
	rec.mu.Unlock()

	// Explicitly acknowledged anonymous proxy.
	open := mirrorOf(t, rec.ts.URL, func(c *registry.Config) {
		c.Upstream.TokenEnv = "TEST_UPSTREAM_TOKEN"
		c.Upstream.AllowAnonymousProxy = true
	})
	if resp, body := open.get("/v1/packs/team/api/1.0.0/manifest.json", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("pull through an acknowledged anonymous proxy: %s %s", resp.Status, body)
	}
}
