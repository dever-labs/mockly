package registry_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// testClock is a clock a test moves by hand.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock { return &testClock{now: time.Now()} }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// mirrorWithClock is mirrorOf with a real index TTL and a clock the test
// controls.
func mirrorWithClock(t *testing.T, upstreamURL string, ttl time.Duration, mutate func(*registry.Config)) (*testServer, *testClock) {
	t.Helper()
	clock := newTestClock()
	m := mirrorOf(t, upstreamURL, func(c *registry.Config) {
		c.Upstream.IndexTTL = ttl
		if mutate != nil {
			mutate(c)
		}
	})
	m.srv.SetClock(clock.Now)
	return m, clock
}

// ── P9a: the merged index ───────────────────────────────────────────────

// TestMirrorRendersAnIndexOncePerLookup is the regression test for the
// anonymous CPU exhaustion on a mirror: every index.json request merged the
// local and upstream indexes again (2.8 s per request for an upstream pack
// with 4000 versions). The merge now happens once per upstream lookup — and
// again only when the local index changes.
func TestMirrorRendersAnIndexOncePerLookup(t *testing.T) {
	up := newServer(t, nil)
	up.publish("team/api:1.0.0", "v1")
	rec := recordUpstream(t, up)
	mirror, clock := mirrorWithClock(t, rec.ts.URL, time.Minute, nil)

	_, first := mirror.get("/v1/packs/team/api/index.json", "")
	for range 50 {
		resp, body := mirror.get("/v1/packs/team/api/index.json", "")
		if resp.StatusCode != http.StatusOK || string(body) != string(first) || resp.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("a repeated index request: %s %q (first: %q)", resp.Status, body, first)
		}
	}
	if got := mirror.srv.MirrorMerges(); got != 1 {
		t.Fatalf("51 index requests within the TTL merged the index %d times, want 1", got)
	}
	if got := rec.count("/index.json"); got != 1 {
		t.Fatalf("51 index requests within the TTL asked the upstream %d times, want 1", got)
	}

	// Pulling a version changes the local index: rendered again, once.
	if resp, _ := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("pull: %s", resp.Status)
	}
	for range 5 {
		if got := strings.Join(indexTags(t, mirror, "team/api"), " "); got != "1.0.0" {
			t.Fatalf("index after the pull: %q", got)
		}
	}
	if got := mirror.srv.MirrorMerges(); got != 2 {
		t.Fatalf("after a pull the index was merged %d times in total, want 2", got)
	}

	// A new upstream version shows once the TTL has passed — not before.
	up.publish("team/api:1.1.0", "v2")
	if got := strings.Join(indexTags(t, mirror, "team/api"), " "); got != "1.0.0" {
		t.Fatalf("index within the TTL: %q, want the cached answer", got)
	}
	clock.advance(2 * time.Minute)
	if got := strings.Join(indexTags(t, mirror, "team/api"), " "); got != "1.0.0 1.1.0" {
		t.Fatalf("index after the TTL: %q, want the new upstream version", got)
	}
	if got := mirror.srv.MirrorMerges(); got != 3 {
		t.Fatalf("after the TTL the index was merged %d times in total, want 3", got)
	}
}

// ── P9b: lookups of unknown names ───────────────────────────────────────

// TestMirrorThrottlesLookupsOfUnknownNames is the regression test for the
// amplification: 20,000 anonymous GETs for made-up names caused 20,001
// upstream requests, and pushed the entries of real packs out of the cache.
func TestMirrorThrottlesLookupsOfUnknownNames(t *testing.T) {
	up := newServer(t, nil)
	up.publish("team/api:1.0.0", "v1")
	rec := recordUpstream(t, up)
	// One lookup of an unknown name, then (the clock stands still) no more.
	mirror, clock := mirrorWithClock(t, rec.ts.URL, time.Minute, func(c *registry.Config) {
		c.Upstream.MaxLookupsPerSecond = 0.001
	})
	// A real pack, mirrored: it has state here.
	if resp, _ := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("pull: %s", resp.Status)
	}
	before := rec.count("/index.json")

	var throttled int
	for i := range 200 {
		for _, p := range []string{"index.json", "1.0.0/pack.tar.gz"} {
			resp, body := mirror.get(fmt.Sprintf("/v1/packs/made/up-%d/%s", i, p), "")
			switch resp.StatusCode {
			case http.StatusTooManyRequests:
				throttled++
				if resp.Header.Get("Retry-After") == "" {
					t.Fatalf("a throttled lookup has no Retry-After")
				}
				errorBody(t, resp, body)
			case http.StatusNotFound:
			default:
				t.Fatalf("GET of a made-up name: %s", resp.Status)
			}
		}
	}
	if got := rec.count("/index.json") - before; got > 1 {
		t.Fatalf("400 requests for 200 made-up names caused %d upstream lookups, want at most 1 (the burst)", got)
	}
	if throttled < 398 {
		t.Fatalf("only %d of 400 requests were throttled", throttled)
	}
	if _, body := mirror.get("/metrics", ""); metricValue(string(body), `mockly_registry_mirror_index_lookups_total{result="throttled"}`) < 398 {
		t.Errorf("throttled lookups are not counted:\n%s", grepLines(string(body), "index_lookups"))
	}

	// The real pack is not subject to any of it: its index is refreshed
	// when its TTL passes, limit or no limit.
	clock.advance(2 * time.Minute) // far too little to earn another token at 0.001/s
	before = rec.count("/v1/packs/team/api/index.json")
	if got := strings.Join(indexTags(t, mirror, "team/api"), " "); got != "1.0.0" {
		t.Fatalf("index of the mirrored pack: %q", got)
	}
	if got := rec.count("/v1/packs/team/api/index.json") - before; got != 1 {
		t.Fatalf("the mirrored pack's index was refreshed %d times after its TTL, want 1", got)
	}
	if resp, _ := mirror.get("/v1/packs/made/up-again/index.json", ""); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("an unknown name after 2 minutes at 0.001 lookups/s: %s, want 429", resp.Status)
	}
	// A publisher's question is not an anonymous one: publishing a new name
	// asks the upstream whatever the limit says.
	mirror.publish("ours/new:1.0.0", "x")
}

// TestMirrorCacheEvictsUnknownNamesFirst: the index cache has a cap, the
// least recently used entry goes first, and the entry of a pack with state
// on this mirror is never the one to go.
func TestMirrorCacheEvictsUnknownNamesFirst(t *testing.T) {
	up := newServer(t, nil)
	up.publish("team/api:1.0.0", "v1")
	up.publish("team/other:1.0.0", "v1")
	rec := recordUpstream(t, up)
	mirror, clock := mirrorWithClock(t, rec.ts.URL, time.Hour, func(c *registry.Config) { c.Upstream.MaxLookupsPerSecond = -1 })
	mirror.srv.SetMirrorLimits(4, registry.UpstreamRetryAfter, registry.MaxConcurrentPulls)

	indexTags(t, mirror, "team/api") // seen upstream: marked, pinned
	for i := range 10 {
		clock.advance(time.Second)
		mirror.get(fmt.Sprintf("/v1/packs/made/up-%d/index.json", i), "")
		if i == 4 {
			clock.advance(time.Second)
			mirror.get("/v1/packs/made/up-0/index.json", "") // evicted by now: looked up again, so it is recent
		}
	}
	cached := mirror.srv.MirrorCached()
	if len(cached) != 4 {
		t.Fatalf("the cache holds %d entries with a cap of 4: %v", len(cached), cached)
	}
	if got := strings.Join(cached, " "); got != "made/up-7 made/up-8 made/up-9 team/api" {
		t.Fatalf("cache = %s; want the pinned pack and the three most recently used names", got)
	}
	// The pinned entry is still served from the cache: no upstream request.
	before := rec.count("/v1/packs/team/api/index.json")
	indexTags(t, mirror, "team/api")
	if got := rec.count("/v1/packs/team/api/index.json") - before; got != 0 {
		t.Fatalf("the mirrored pack's index was fetched again (%d requests): its cache entry was evicted", got)
	}
	// Pinned entries alone may exceed the cap — there are only as many as
	// there are real packs with state here.
	mirror.srv.SetMirrorLimits(1, registry.UpstreamRetryAfter, registry.MaxConcurrentPulls)
	indexTags(t, mirror, "team/other")
	if got := strings.Join(mirror.srv.MirrorCached(), " "); !strings.Contains(got, "team/api") || !strings.Contains(got, "team/other") {
		t.Fatalf("cache = %s; want both packs with local state kept", got)
	}
	if registry.MaxCachedIndexes != 4096 {
		t.Errorf("the production cache cap is %d", registry.MaxCachedIndexes)
	}
}

// TestMirrorRetriesAFailedLookupOnlyAfterAWhile: while the upstream is down
// every request is answered from the remembered failure, and the upstream
// is asked again once upstreamRetryAfter has passed — not on every request,
// and not only after a whole TTL.
func TestMirrorRetriesAFailedLookupOnlyAfterAWhile(t *testing.T) {
	up := newServer(t, nil)
	up.publish("team/api:1.0.0", "v1")
	rec := recordUpstream(t, up)
	mirror, clock := mirrorWithClock(t, rec.ts.URL, time.Hour, nil)
	rec.down.Store(true)
	for range 10 {
		if resp, _ := mirror.get("/v1/packs/team/api/index.json", ""); resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("index with the upstream down: %s, want 502", resp.Status)
		}
	}
	if got := rec.count("/index.json"); got != 1 {
		t.Fatalf("10 requests with the upstream down asked it %d times, want 1", got)
	}
	clock.advance(registry.UpstreamRetryAfter - time.Second)
	mirror.get("/v1/packs/team/api/index.json", "")
	if got := rec.count("/index.json"); got != 1 {
		t.Fatalf("the upstream was asked again %s after a failure (retry after %s)", registry.UpstreamRetryAfter-time.Second, registry.UpstreamRetryAfter)
	}
	rec.down.Store(false)
	clock.advance(2 * time.Second)
	if got := strings.Join(indexTags(t, mirror, "team/api"), " "); got != "1.0.0" {
		t.Fatalf("index once the upstream is back: %q", got)
	}
	if got := rec.count("/index.json"); got != 2 {
		t.Fatalf("the upstream was asked %d times in total, want 2", got)
	}
}

// ── P9c: publishing a new name ──────────────────────────────────────────

// TestPublishToAMirrorAsksTheUpstreamFresh is the regression test for the
// window in which a local publish could take a name the upstream had just
// gained: the mirror remembered "the upstream has no such pack" and trusted
// that for a few seconds.
func TestPublishToAMirrorAsksTheUpstreamFresh(t *testing.T) {
	up := newServer(t, nil)
	rec := recordUpstream(t, up)
	mirror, _ := mirrorWithClock(t, rec.ts.URL, time.Hour, nil)

	// Nobody has team/api yet, and the mirror has just been told so.
	if resp, _ := mirror.get("/v1/packs/team/api/index.json", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("index of a pack nobody has: %s", resp.Status)
	}
	// The upstream gains it. On the mirror's clock no time has passed.
	up.publish("team/api:1.0.0", "the upstream's")

	ref := mirror.ref("team/api:1.0.0")
	_, _, err := mirror.client(adminToken).Publish(context.Background(), ref, buildPack(t, ref, "a local impostor", "d"))
	if !errors.Is(err, pack.ErrVersionExists) || !strings.Contains(err.Error(), "upstream") {
		t.Fatalf("publishing a name the upstream gained a moment ago: err = %v, want a 409", err)
	}
	if _, err := os.Stat(filepath.Join(mirror.storage, "v1", "packs", "team", "api")); !os.IsNotExist(err) {
		t.Fatalf("the impostor was stored: %v", err)
	}
	if got := rec.count("/v1/packs/team/api/index.json"); got != 2 {
		t.Fatalf("the upstream was asked %d times about the name, want 2 (the read, and the publish's own fresh look)", got)
	}
	// And what the mirror serves under the name is the upstream's.
	if _, _, err := install(t, mirror.ref("team/api:1.0.0"), ""); err != nil {
		t.Fatalf("installing the upstream's pack through the mirror: %v", err)
	}
}

// ── P9d: what an upstream may send ──────────────────────────────────────

// TestMirrorDoesNotFollowRedirects is the regression test for the blind
// SSRF: a hostile (or compromised) upstream answered with a redirect to an
// address only the mirror could reach, and the mirror fetched it.
func TestMirrorDoesNotFollowRedirects(t *testing.T) {
	up := newServer(t, func(c *registry.Config) { c.Private = true })
	up.publish("team/api:1.0.0", "v1")
	// The "internal service": it would happily serve the upstream's files.
	var internalHits atomic.Int32
	var internalAuth atomic.Value
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
		internalAuth.Store(r.Header.Get("Authorization"))
		r.Header.Set("Authorization", "Bearer "+readToken)
		up.ts.Config.Handler.ServeHTTP(w, r)
	}))
	defer internal.Close()
	rec := recordUpstream(t, up)
	const upstreamSecret = readToken
	t.Setenv("TEST_UPSTREAM_TOKEN", upstreamSecret)
	var logs syncBuffer
	newMirror := func() *testServer {
		return newServerLogging(t, func(c *registry.Config) {
			c.LogFormat = "json"
			c.Upstream = &registry.UpstreamConfig{URL: rec.ts.URL, IndexTTL: time.Nanosecond, TokenEnv: "TEST_UPSTREAM_TOKEN", AllowAnonymousProxy: true}
		}, &logs)
	}

	for _, status := range []int{http.StatusFound, http.StatusMovedPermanently, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, redirected := range []string{"/index.json", "/manifest.json", "/info.json", "/pack.tar.gz"} {
			rec.handle(func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, redirected) {
					return false
				}
				http.Redirect(w, r, internal.URL+r.URL.Path, status)
				return true
			})
			mirror := newMirror() // nothing cached, nothing stored
			for _, p := range []string{"/v1/packs/team/api/index.json", "/v1/packs/team/api/1.0.0/pack.tar.gz"} {
				resp, body := mirror.get(p, "")
				if redirected == "/index.json" || strings.HasSuffix(p, "pack.tar.gz") {
					if resp.StatusCode != http.StatusBadGateway {
						t.Fatalf("GET %s with the upstream redirecting %s (%d): %s, want 502", p, redirected, status, resp.Status)
					}
				}
				if strings.Contains(string(body), internal.URL) {
					t.Errorf("the error names the redirect target: %s", body)
				}
			}
			if got := internalHits.Load(); got != 0 {
				t.Fatalf("the mirror followed a %d redirect of %s to another origin (%d requests arrived there, Authorization %q)",
					status, redirected, got, internalAuth.Load())
			}
			if _, err := os.Stat(filepath.Join(mirror.storage, "v1")); !os.IsNotExist(err) {
				t.Fatalf("something was stored from an upstream redirecting %s: %v", redirected, err)
			}
			mirror.close()
		}
	}
	// The upstream token went to the upstream — and is in no log line.
	rec.mu.Lock()
	for i, a := range rec.auth {
		if a != "Bearer "+upstreamSecret {
			t.Errorf("upstream request %s carried Authorization %q", rec.paths[i], a)
		}
	}
	rec.mu.Unlock()
	if strings.Contains(logs.String(), upstreamSecret) {
		t.Errorf("the upstream token is in the log:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "upstream index unavailable") {
		t.Errorf("the refused redirects were not logged as upstream failures:\n%s", logs.String())
	}

	// Without the redirects the same configuration works.
	rec.handle(func(http.ResponseWriter, *http.Request) bool { return false })
	if resp, _ := newMirror().get("/v1/packs/team/api/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("pull once the upstream stops redirecting: %s", resp.Status)
	}
}

// upstreamIndex serves a hand-written index.json for team/api in front of a
// real upstream.
func upstreamIndex(rec *recordingUpstream, index string) {
	rec.handle(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/packs/team/api/index.json" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, index) //nolint:errcheck,gosec
		return true
	})
}

// TestMirrorIgnoresUpstreamVersionsItCannotServe is the regression test for
// an upstream index with tags that aren't versions turning every request
// for the pack into a 500 — after the junk had been persisted.
func TestMirrorIgnoresUpstreamVersionsItCannotServe(t *testing.T) {
	up := newServer(t, nil)
	up.publish("team/api:1.0.0", "v1")
	rec := recordUpstream(t, up)
	_, realIndex := up.get("/v1/packs/team/api/index.json", "")
	var real pack.Index
	if err := json.Unmarshal(realIndex, &real); err != nil {
		t.Fatal(err)
	}
	junk := real
	at := real.Versions[0].PublishedAt
	junk.Latest = "not-a-version"
	junk.Versions = append([]pack.IndexVersion{
		{Tag: "not-a-version", PublishedAt: at, SHA256: strings.Repeat("0", 64)},
		{Tag: "latest", PublishedAt: at, SHA256: strings.Repeat("0", 64)},
		{Tag: "../../../etc/passwd", PublishedAt: at, SHA256: strings.Repeat("0", 64)},
		{Tag: "^2.0.0", PublishedAt: at, SHA256: strings.Repeat("0", 64)},
		{Tag: "", PublishedAt: at},
		{Tag: "3.0.0", PublishedAt: at, SHA256: "not a digest"},
		{Tag: "1.0.0", PublishedAt: at, SHA256: strings.Repeat("f", 64)}, // listed twice: the first wins... which is this one
	}, real.Versions...)
	// Put the real entry first so the duplicate that follows is the junk.
	junk.Versions[6], junk.Versions[7] = junk.Versions[7], junk.Versions[6]
	data, err := json.Marshal(junk)
	if err != nil {
		t.Fatal(err)
	}
	upstreamIndex(rec, string(data))

	var logs syncBuffer
	mirror := newServerLogging(t, func(c *registry.Config) {
		c.LogFormat = "json"
		c.Upstream = &registry.UpstreamConfig{URL: rec.ts.URL, IndexTTL: time.Nanosecond}
	}, &logs)
	for range 3 {
		if got := strings.Join(indexTags(t, mirror, "team/api"), " "); got != "1.0.0" {
			t.Fatalf("mirror index = %q, want only the one real version", got)
		}
	}
	_, body := mirror.get("/v1/packs/team/api/index.json", "")
	var served pack.Index
	if err := json.Unmarshal(body, &served); err != nil || served.Latest != "1.0.0" || served.Versions[0].SHA256 != real.Versions[0].SHA256 {
		t.Fatalf("served index = %s (%v)", body, err)
	}
	// What was persisted is the cleaned index, not the upstream's bytes.
	persisted, err := os.ReadFile(filepath.Join(mirror.storage, "_upstream", "v1", "packs", "team", "api", "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"not-a-version", "etc/passwd", "^2.0.0", "not a digest", strings.Repeat("f", 64)} {
		if strings.Contains(string(persisted), bad) {
			t.Errorf("the persisted upstream index contains %q:\n%s", bad, persisted)
		}
	}
	if strings.Contains(logs.String(), `"status":500`) {
		t.Errorf("the junk index produced a 500:\n%s", grepLines(logs.String(), `"status":500`))
	}
	if !strings.Contains(logs.String(), `"ignored":7`) {
		t.Errorf("the ignored entries were not logged:\n%s", grepLines(logs.String(), "ignor"))
	}
	// The real version still pulls; the others don't exist.
	if _, _, err := install(t, mirror.ref("team/api:1.0.0"), ""); err != nil {
		t.Fatalf("installing the real version through the mirror: %v", err)
	}
	if resp, _ := mirror.get("/v1/packs/team/api/3.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a version with an invalid digest: %s, want 404", resp.Status)
	}
	// And after a restart with the upstream down, the stale copy is used —
	// the clean one.
	rec.down.Store(true)
	mirror.close()
	again := mirrorOf(t, rec.ts.URL, func(c *registry.Config) { c.Storage = mirror.storage })
	if got := strings.Join(indexTags(t, again, "team/api"), " "); got != "1.0.0" {
		t.Fatalf("stale index after a restart = %q", got)
	}
	// Also when what is on disk is junk an earlier version persisted as it
	// came: it is cleaned on the way in, not served.
	again.close()
	if err := os.WriteFile(filepath.Join(mirror.storage, "_upstream", "v1", "packs", "team", "api", "index.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	var logs2 syncBuffer
	old := newServerLogging(t, func(c *registry.Config) {
		c.Storage, c.LogFormat = mirror.storage, "json"
		c.Upstream = &registry.UpstreamConfig{URL: rec.ts.URL, IndexTTL: time.Nanosecond}
	}, &logs2)
	if got := strings.Join(indexTags(t, old, "team/api"), " "); got != "1.0.0" {
		t.Fatalf("index from a junk stale copy with the upstream down = %q, want only the real version", got)
	}
	if strings.Contains(logs2.String(), `"status":500`) {
		t.Errorf("a junk stale copy produced a 500:\n%s", grepLines(logs2.String(), `"status":500`))
	}
}

// TestMirrorRejectsInconsistentUpstreams: everything an upstream says about
// a version has to agree before any of it is stored — and nothing is, not
// even an origin marker, for an index that isn't the pack's.
func TestMirrorRejectsInconsistentUpstreams(t *testing.T) {
	notStored := func(t *testing.T, mirror *testServer) {
		t.Helper()
		if _, err := os.Stat(filepath.Join(mirror.storage, "v1", "packs", "team", "api")); !os.IsNotExist(err) {
			t.Fatalf("something of the inconsistent pack was stored: %v", err)
		}
	}

	t.Run("the index's digest is not the manifest's", func(t *testing.T) {
		up := newServer(t, nil)
		up.publish("team/api:1.0.0", "v1")
		rec := recordUpstream(t, up)
		_, realIndex := up.get("/v1/packs/team/api/index.json", "")
		var ix pack.Index
		if err := json.Unmarshal(realIndex, &ix); err != nil {
			t.Fatal(err)
		}
		ix.Versions[0].SHA256 = strings.Repeat("a", 64)
		data, _ := json.Marshal(ix)
		upstreamIndex(rec, string(data))
		var logs syncBuffer
		mirror := newServerLogging(t, func(c *registry.Config) {
			c.Upstream = &registry.UpstreamConfig{URL: rec.ts.URL, IndexTTL: time.Nanosecond}
		}, &logs)
		if resp, _ := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("pull with an index digest that isn't the manifest's: %s, want 502", resp.Status)
		}
		notStored(t, mirror)
		if !strings.Contains(logs.String(), "differs from its index's") {
			t.Errorf("the mismatch is not what was logged:\n%s", logs.String())
		}
		if rec.count("/pack.tar.gz") != 0 {
			t.Errorf("the tarball was downloaded although the manifest already disagreed with the index")
		}
	})

	t.Run("the index is another pack's", func(t *testing.T) {
		up := newServer(t, nil)
		up.publish("team/api:1.0.0", "v1")
		up.publish("team/other:1.0.0", "v1")
		rec := recordUpstream(t, up)
		_, otherIndex := up.get("/v1/packs/team/other/index.json", "")
		upstreamIndex(rec, string(otherIndex))
		mirror := mirrorOf(t, rec.ts.URL, nil)
		if resp, _ := mirror.get("/v1/packs/team/api/index.json", ""); resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("index when the upstream serves another pack's: %s, want 502", resp.Status)
		}
		if resp, _ := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("pull when the upstream serves another pack's index: %s, want 502", resp.Status)
		}
		notStored(t, mirror)
		if entries, _ := os.ReadDir(filepath.Join(mirror.storage, "_upstream")); len(entries) != 0 {
			t.Fatalf("an index for the wrong pack left upstream state behind: %v", entries)
		}
		// So the name is still free for a local publish once the upstream
		// says, properly, that it doesn't have it.
		rec.handle(func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasPrefix(r.URL.Path, "/v1/packs/team/api/") {
				http.NotFound(w, r)
				return true
			}
			return false
		})
		mirror.publish("team/api:1.0.0", "ours")
	})

	t.Run("the tarball was built as another pack", func(t *testing.T) {
		up := newServer(t, nil)
		up.publish("team/api:1.0.0", "v1")
		// A manifest and info that name team/api:1.0.0 and state the digest
		// of a tarball that is a perfectly valid pack — of another name.
		otherRef := up.ref("team/other:1.0.0")
		other := buildPack(t, otherRef, "v1", "d")
		_, manifestRaw := up.get("/v1/packs/team/api/1.0.0/manifest.json", "")
		var m map[string]any
		if err := json.Unmarshal(manifestRaw, &m); err != nil {
			t.Fatal(err)
		}
		m["tarball"] = map[string]any{"sha256": hexSHA256(string(other)), "size_bytes": len(other)}
		forged, _ := json.Marshal(m)
		rec := recordUpstream(t, up)
		rec.handle(func(w http.ResponseWriter, r *http.Request) bool {
			switch r.URL.Path {
			case "/v1/packs/team/api/1.0.0/manifest.json":
				w.Write(forged) //nolint:errcheck,gosec
			case "/v1/packs/team/api/1.0.0/pack.tar.gz":
				w.Write(other) //nolint:errcheck,gosec
			case "/v1/packs/team/api/index.json":
				_, _ = fmt.Fprintf(w, `{"schema_version":1,"name":"team/api","latest":"1.0.0","versions":[{"tag":"1.0.0","published_at":"2026-01-01T00:00:00Z","sha256":%q}]}`, hexSHA256(string(other)))
			default:
				return false
			}
			return true
		})
		var logs syncBuffer
		mirror := newServerLogging(t, func(c *registry.Config) {
			c.Upstream = &registry.UpstreamConfig{URL: rec.ts.URL, IndexTTL: time.Nanosecond}
		}, &logs)
		if resp, _ := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("pull of a tarball built as another pack: %s, want 502\n%s", resp.Status, logs.String())
		}
		notStored(t, mirror)
		if !strings.Contains(logs.String(), "mirror pull failed") {
			t.Errorf("the failed pull was not logged:\n%s", logs.String())
		}
	})
}

// TestMirrorPullSlots: however many versions are asked for at once, only so
// many are downloaded from the upstream at a time.
func TestMirrorPullSlots(t *testing.T) {
	up := newServer(t, nil)
	const versions = 8
	for i := range versions {
		up.publish(fmt.Sprintf("team/api:1.%d.0", i), "v")
	}
	rec := recordUpstream(t, up)
	rec.tarballDelay = 150 * time.Millisecond
	mirror := mirrorOf(t, rec.ts.URL, nil)
	mirror.srv.SetMirrorLimits(registry.MaxCachedIndexes, registry.UpstreamRetryAfter, 2)

	var wg sync.WaitGroup
	for i := range versions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if resp, _ := mirror.get(fmt.Sprintf("/v1/packs/team/api/1.%d.0/pack.tar.gz", i), ""); resp.StatusCode != http.StatusOK {
				t.Errorf("pull of 1.%d.0: %s", i, resp.Status)
			}
		}()
	}
	wg.Wait()
	if got := rec.maxTarballs.Load(); got != 2 {
		t.Fatalf("%d versions pulled at once ran %d downloads at a time, want exactly 2 (the slot limit)", versions, got)
	}
	if registry.MaxConcurrentPulls != 4 {
		t.Errorf("the production pull limit is %d", registry.MaxConcurrentPulls)
	}
}

// TestMirrorImportUpdatesSearch: a version pulled through the mirror is in
// the very next search.
func TestMirrorImportUpdatesSearch(t *testing.T) {
	up := newServer(t, nil)
	up.publish("team/api:1.0.0", "v1")
	mirror := mirrorOf(t, up.ts.URL, nil)
	if got := search(t, mirror, "q=api"); got.Total != 0 {
		t.Fatalf("search before anything is mirrored: %+v", got)
	}
	if resp, _ := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("pull: %s", resp.Status)
	}
	if got := search(t, mirror, "q=api"); got.Total != 1 || got.Results[0].Name != "team/api" || got.Results[0].Latest != "1.0.0" {
		t.Fatalf("search right after a pull: %+v, want the mirrored pack", got)
	}
}

// ── a name belongs to one side: the races ───────────────────────────────

// TestUploadLosesToAnUpstreamClaim: a publish of a new name is admitted (the
// upstream doesn't have it), and while its upload is still arriving the
// upstream gains the pack and the mirror sees it. The name is the
// upstream's by the time the upload is stored, so it isn't.
func TestUploadLosesToAnUpstreamClaim(t *testing.T) {
	up := newServer(t, nil)
	rec := recordUpstream(t, up)
	mirror := serveWith(t, func(c *registry.Config) {
		c.Upstream = &registry.UpstreamConfig{URL: rec.ts.URL, IndexTTL: time.Nanosecond}
	}, nil)
	tarball := buildPack(t, mirror.ref("team/api:1.0.0"), "a local pack", "d")
	half := len(tarball) / 2

	conn, br := rawPut(t, mirror.addr, "/v1/packs/team/api/1.0.0", adminToken, int64(len(tarball)), false)
	if _, err := conn.Write(tarball[:half]); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the upload to be admitted and arriving", mirror.uploading)

	// Meanwhile: the upstream publishes the name, and a reader asks the
	// mirror about it.
	up.publish("team/api:2.0.0", "the upstream's pack")
	if resp, body := mirror.get("/v1/packs/team/api/index.json"); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "2.0.0") {
		t.Fatalf("mirror index of the pack the upstream just gained: %s %s", resp.Status, body)
	}

	if _, err := conn.Write(tarball[half:]); err != nil {
		t.Fatal(err)
	}
	resp := readResponse(t, conn, br, 10*time.Second)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(bodyOf(resp), "upstream") {
		t.Fatalf("the upload that lost the name: %s %s, want 409", resp.Status, bodyOf(resp))
	}
	if _, err := os.Stat(filepath.Join(mirror.storage, "v1", "packs", "team", "api")); !os.IsNotExist(err) {
		t.Fatalf("the local pack was stored under a name that became the upstream's: %v", err)
	}
	if got := metricValue(gatherMetrics(t, mirror.srv), `mockly_registry_publishes_total{result="upstream_conflict"}`); got != 1 {
		t.Errorf(`publishes_total{result="upstream_conflict"} = %v, want 1`, got)
	}
	// The mirror serves the upstream's pack, and only that.
	if resp, _ := mirror.get("/v1/packs/team/api/2.0.0/pack.tar.gz"); resp.StatusCode != http.StatusOK {
		t.Fatalf("pulling the upstream's version: %s", resp.Status)
	}
	if resp, _ := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("the local version under the upstream's name: %s, want 404", resp.Status)
	}
}

// TestPullLosesToALocalPublish: a pull of an upstream version is under way
// when the upstream drops the pack and the name is published locally. The
// name is local by the time the pull would store what it fetched, so it
// doesn't — neither the version nor an origin marker.
func TestPullLosesToALocalPublish(t *testing.T) {
	up := newServer(t, nil)
	up.publish("team/api:1.0.0", "the upstream's pack")
	rec := recordUpstream(t, up)
	var gone atomic.Bool
	release := make(chan struct{})
	arrived := make(chan struct{}, 1)
	rec.handle(func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case strings.HasSuffix(r.URL.Path, "/pack.tar.gz"):
			select {
			case arrived <- struct{}{}:
			default:
			}
			<-release // the pull is mid-download for as long as the test likes
			return false
		case gone.Load() && strings.HasSuffix(r.URL.Path, "/index.json"):
			http.NotFound(w, r)
			return true
		}
		return false
	})
	mirror := mirrorOf(t, rec.ts.URL, nil)

	pulled := make(chan int, 1)
	go func() {
		resp, _ := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", "")
		pulled <- resp.StatusCode
	}()
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the pull never reached the upstream's tarball")
	}

	// The upstream no longer has the pack; the name is published here.
	gone.Store(true)
	local := mirror.publish("team/api:5.0.0", "a local pack")
	close(release)

	if status := <-pulled; status != http.StatusNotFound {
		t.Fatalf("the pull that lost the name: %d, want 404", status)
	}
	if _, err := os.Stat(filepath.Join(mirror.storage, "v1", "packs", "team", "api", "1.0.0")); !os.IsNotExist(err) {
		t.Fatalf("the upstream's version was stored into a local pack: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mirror.storage, "_upstream", "v1", "packs", "team", "api", "origin.json")); !os.IsNotExist(err) {
		t.Fatalf("a local pack was marked as the upstream's: %v", err)
	}
	if got := strings.Join(indexTags(t, mirror, "team/api"), " "); got != "5.0.0" {
		t.Fatalf("index of the local pack = %q, want only its own version", got)
	}
	// It stays a local pack: it can be published to again.
	mirror.publish("team/api:5.0.1", "more of the local pack")
	if _, _, err := install(t, local, ""); err != nil {
		t.Fatalf("installing the local pack: %v", err)
	}
}
