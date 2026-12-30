package registry_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

// search runs GET /v1/search with the given raw query string.
func search(t *testing.T, s *testServer, query string) registry.SearchResponse {
	t.Helper()
	resp, body := s.get("/v1/search?"+query, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("search %q: %s %s", query, resp.Status, body)
	}
	var out registry.SearchResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// publishStatus publishes tarball as ref and returns the HTTP status and
// the registry's error message (if any).
func publishStatus(t *testing.T, s *testServer, token string, ref pack.Reference, tarball []byte) (int, string) {
	t.Helper()
	_, created, err := s.client(token).Publish(context.Background(), ref, tarball)
	var se *pack.StatusError
	switch {
	case err == nil && created:
		return http.StatusCreated, ""
	case err == nil:
		return http.StatusOK, ""
	case errors.As(err, &se):
		return se.Status, se.Detail
	case errors.Is(err, pack.ErrVersionExists):
		return http.StatusConflict, err.Error()
	}
	t.Fatalf("publish %s: %v", ref, err)
	return 0, ""
}

// ── P5: search entries ──────────────────────────────────────────────────

// TestSearchEntriesAreUpdatedOnlyByChanges is the regression test for any
// publisher being able to keep search slow for everyone: every publish —
// including the unchanged re-publish, which costs its sender nothing —
// threw the whole search cache away, and each search that followed rebuilt
// it from disk (165 ms at 1500 packs, concurrently). The entries are now
// kept up to date one pack at a time, and only by a publish that stored
// something.
func TestSearchEntriesAreUpdatedOnlyByChanges(t *testing.T) {
	s := newServer(t, nil)
	ref := s.ref("team/api:1.0.0")
	tarball := buildPack(t, ref, "v1", "first description")
	if status, _ := publishStatus(t, s, adminToken, ref, tarball); status != http.StatusCreated {
		t.Fatalf("first publish: %d", status)
	}
	if got := search(t, s, "q=first"); got.Total != 1 || got.Results[0].Latest != "1.0.0" || got.Results[0].Versions != 1 {
		t.Fatalf("search after the first publish: %+v", got)
	}
	updates := s.srv.SummaryUpdates()

	for range 20 {
		if status, _ := publishStatus(t, s, adminToken, ref, tarball); status != http.StatusOK {
			t.Fatalf("unchanged re-publish: %d, want 200", status)
		}
		search(t, s, "q=first")
	}
	if got := s.srv.SummaryUpdates() - updates; got != 0 {
		t.Fatalf("20 unchanged re-publishes refreshed search entries %d times, want 0", got)
	}
	// Refused publishes don't either.
	if status, _ := publishStatus(t, s, adminToken, ref, buildPack(t, ref, "other bytes", "d")); status != http.StatusConflict {
		t.Fatalf("different bytes for a published tag: %d, want 409", status)
	}
	if got := s.srv.SummaryUpdates() - updates; got != 0 {
		t.Fatalf("a refused publish refreshed search entries %d times", got)
	}

	// A new version does — exactly once, and the very next search has it.
	ref2 := s.ref("team/api:1.1.0")
	if status, _ := publishStatus(t, s, adminToken, ref2, buildPack(t, ref2, "v2", "second description")); status != http.StatusCreated {
		t.Fatalf("second version: %d", status)
	}
	if got := s.srv.SummaryUpdates() - updates; got != 1 {
		t.Fatalf("a new version refreshed search entries %d times, want 1", got)
	}
	if got := search(t, s, "q=second"); got.Total != 1 || got.Results[0].Latest != "1.1.0" || got.Results[0].Versions != 2 {
		t.Fatalf("search after the second version: %+v", got)
	}
	if got := search(t, s, "q=first"); got.Total != 0 {
		t.Fatalf("the previous latest version's description still matches: %+v", got)
	}
	// Entries stay sorted by name as packs come and go between them.
	for _, name := range []string{"team/zz", "aaa/first", "team/a"} {
		s.publish(name+":1.0.0", "x")
	}
	var names []string
	for _, r := range search(t, s, "").Results {
		names = append(names, r.Name)
	}
	if got := strings.Join(names, " "); got != "aaa/first team/a team/api team/zz" {
		t.Fatalf("search results = %s, want them sorted by name", got)
	}
	// What a restart would read from disk is what is in memory.
	if got := gauge(t, s, "mockly_registry_packs"); got != 4 {
		t.Errorf("mockly_registry_packs = %v, want 4", got)
	}
	if got := gauge(t, s, "mockly_registry_versions"); got != 5 {
		t.Errorf("mockly_registry_versions = %v, want 5", got)
	}
}

// ── P3: search limits ───────────────────────────────────────────────────

// TestSearchQueryLimits is the regression test for the anonymous search
// that cost 2.3 s of CPU: a megabyte of q with 330,000 terms, each matched
// against every pack.
func TestSearchQueryLimits(t *testing.T) {
	s := newServer(t, nil)
	s.publish("team/api:1.0.0", "v1")
	status := func(q string) int {
		resp, body := s.get("/v1/search?q="+q, "")
		if resp.StatusCode != http.StatusOK {
			errorBody(t, resp, body)
		}
		return resp.StatusCode
	}
	if got := status(strings.Repeat("a", 256)); got != http.StatusOK {
		t.Errorf("a 256-byte q: %d, want 200", got)
	}
	if got := status(strings.Repeat("a", 257)); got != http.StatusBadRequest {
		t.Errorf("a 257-byte q: %d, want 400", got)
	}
	if got := status("a+b+c+d+e+f+g+h"); got != http.StatusOK {
		t.Errorf("8 terms: %d, want 200", got)
	}
	if got := status("a+b+c+d+e+f+g+h+i"); got != http.StatusBadRequest {
		t.Errorf("9 terms: %d, want 400", got)
	}
	// Repeating a term doesn't add work, so it isn't counted twice.
	if got := status(strings.Repeat("api+", 40) + "team"); got != http.StatusOK {
		t.Errorf("two distinct terms, repeated: %d, want 200", got)
	}
	if got := search(t, s, "q="+strings.Repeat("api+", 40)+"TEAM"); got.Total != 1 {
		t.Errorf("repeated terms changed the result: %+v", got)
	}
}

// seedPacks stores n minimal packs straight into a storage directory.
func seedPacks(t *testing.T, storage string, n int) {
	t.Helper()
	layout := pack.Layout{Root: storage}
	for i := range n {
		name := fmt.Sprintf("seed/p%04d", i)
		ref, err := pack.ParseReference("reg.example/" + name + ":1.0.0")
		if err != nil {
			t.Fatal(err)
		}
		tarball := packWithMetadata(t,
			`{"schema_version":1,"name":"`+name+`","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{}}`,
			`{"schema_version":1,"name":"`+name+`","tag":"1.0.0"}`)
		if _, err := layout.Publish(ref, tarball, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
}

// TestSearchLimitIsCapped: however many results a client asks for, a page
// holds at most 200.
func TestSearchLimitIsCapped(t *testing.T) {
	dir := t.TempDir()
	seedPacks(t, dir, registry.MaxSearchLimit+25)
	s := newServer(t, func(c *registry.Config) { c.Storage = dir })
	got := search(t, s, "limit=100000")
	if got.Total != registry.MaxSearchLimit+25 || len(got.Results) != registry.MaxSearchLimit {
		t.Fatalf("limit=100000: %d results of %d, want %d", len(got.Results), got.Total, registry.MaxSearchLimit)
	}
	if got := search(t, s, fmt.Sprintf("limit=100000&offset=%d", registry.MaxSearchLimit)); len(got.Results) != 25 {
		t.Fatalf("the second page: %d results, want 25", len(got.Results))
	}
	if got := search(t, s, ""); len(got.Results) != 50 {
		t.Fatalf("the default page: %d results, want 50", len(got.Results))
	}
}

// ── P6: quotas ──────────────────────────────────────────────────────────

// TestMinFreeBytes: with less free space than min_free_bytes a publish is
// refused with 507 before its body is read; reads and readiness are not
// affected, and the state is visible in /readyz and the storage gauges.
func TestMinFreeBytes(t *testing.T) {
	if _, body := newServer(t, nil).get("/readyz", ""); !strings.Contains(string(body), `"free_bytes"`) {
		t.Skip("free space can't be measured on this platform")
	}
	s := newServer(t, nil)
	s.publish("team/api:1.0.0", "v1")
	s.close()
	// The same storage, now on a "volume" that must keep an exabyte free.
	var logs syncBuffer
	s = newServerLogging(t, func(c *registry.Config) { c.Storage, c.MinFreeBytes, c.LogFormat = s.storage, 1<<60, "json" }, &logs)
	if !strings.Contains(logs.String(), "below min_free_bytes") {
		t.Errorf("startup didn't log that the storage is low on space:\n%s", logs.String())
	}

	ref := s.ref("team/api:1.0.1")
	status, msg := publishStatus(t, s, adminToken, ref, buildPack(t, ref, "v2", "d"))
	if status != http.StatusInsufficientStorage || !strings.Contains(msg, "low on storage space") {
		t.Fatalf("publish below min_free_bytes: %d %q, want 507", status, msg)
	}
	// Decided before the body: nothing was staged.
	conn, br := rawPut(t, s.host, "/v1/packs/team/api/1.0.2", adminToken, 1<<20, true)
	if resp := readResponse(t, conn, br, 5*time.Second); resp.StatusCode != http.StatusInsufficientStorage {
		t.Fatalf("publish below min_free_bytes, body unsent: %s, want 507", resp.Status)
	}
	if entries, _ := os.ReadDir(filepath.Join(s.storage, "_staging")); len(entries) != 0 {
		t.Fatalf("a publish refused for lack of space was staged: %v", entries)
	}

	status2, ready := readyz(t, s)
	if status2 != http.StatusOK || ready.Status != "degraded" || !ready.Storage.Writable || ready.Storage.AcceptingPublishes || ready.Storage.MinFreeBytes != 1<<60 {
		t.Fatalf("GET /readyz below min_free_bytes: %d %+v; want 200, degraded, writable, not accepting publishes", status2, ready)
	}
	for name, want := range map[string]float64{
		"mockly_registry_storage_ready": 0, "mockly_registry_storage_readable": 1, "mockly_registry_storage_writable": 1,
		"mockly_registry_storage_min_free_bytes": 1 << 60,
	} {
		if got := gauge(t, s, name); got != want {
			t.Errorf("%s = %v below min_free_bytes, want %v", name, got, want)
		}
	}
	_, metrics := s.get("/metrics", "")
	if got := metricValue(string(metrics), `mockly_registry_publishes_total{result="insufficient_storage"}`); got != 2 {
		t.Errorf(`publishes_total{result="insufficient_storage"} = %v, want 2`, got)
	}
	if resp, _ := s.get("/v1/packs/team/api/1.0.0/pack.tar.gz", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("a read below min_free_bytes: %s", resp.Status)
	}
	// An unchanged re-publish needs no space, but is not special-cased: the
	// volume is to be left alone until an operator has made room.
	ref0 := s.ref("team/api:1.0.0")
	if status, _ := publishStatus(t, s, adminToken, ref0, buildPack(t, ref0, "v1", "d")); status != http.StatusInsufficientStorage {
		t.Errorf("re-publish below min_free_bytes: %d, want 507", status)
	}
}

// TestFreeSpaceIsMeasuredAfterEveryUpload: the look at the volume is cached
// (a second, for probes and scrapes), but an upload is never admitted
// against free space measured before the previous upload was stored — and
// uploads that are still arriving count for what they have said they will
// take.
func TestFreeSpaceIsMeasuredAfterEveryUpload(t *testing.T) {
	defer registry.SetReadyCacheFor(time.Hour)()
	var free atomic.Uint64
	free.Store(1 << 30)
	var looks atomic.Int32
	defer registry.SetDiskSpace(func(string) (uint64, uint64, bool) {
		looks.Add(1)
		return free.Load(), 4 << 30, true
	})()
	s := newServer(t, func(c *registry.Config) { c.MinFreeBytes = 100 << 20 })

	ref := s.ref("team/api:1.0.0")
	if status, msg := publishStatus(t, s, adminToken, ref, buildPack(t, ref, "v1", "d")); status != http.StatusCreated {
		t.Fatalf("publish with 1 GiB free: %d %s", status, msg)
	}

	// Uploads in flight are counted: with room for exactly one more 60 MiB
	// upload above the reserve, a second one that arrives while the first
	// is still coming in is refused. (The cached look at the volume is an
	// hour from expiring; the publish above made the next one look again.)
	free.Store(100<<20 + 100<<20)
	first, _ := rawPut(t, s.host, "/v1/packs/team/big/1.0.0", adminToken, 60<<20, false)
	if _, err := first.Write(make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first upload to be admitted", func() bool {
		_, body := s.get("/metrics", "")
		return metricValue(string(body), "mockly_registry_uploads_in_flight") == 1
	})
	conn, br := rawPut(t, s.host, "/v1/packs/team/big/1.0.1", teamToken, 60<<20, true)
	resp := readResponse(t, conn, br, 5*time.Second)
	if resp.StatusCode != http.StatusInsufficientStorage || !strings.Contains(bodyOf(resp), "uploads in progress") {
		t.Fatalf("a second 60 MiB upload with room for one: %s %s, want 507", resp.Status, bodyOf(resp))
	}
	// A small one still fits beside it.
	ref = s.ref("team/api:1.0.1")
	if status, msg := publishStatus(t, s, teamToken, ref, buildPack(t, ref, "v2", "d")); status != http.StatusCreated {
		t.Fatalf("a small publish beside a large upload in flight: %d %s", status, msg)
	}

	// The volume is nearly full now (something else filled it, say). No
	// time has passed as far as the cache is concerned.
	free.Store(50 << 20)
	ref = s.ref("team/api:1.0.2")
	status, msg := publishStatus(t, s, adminToken, ref, buildPack(t, ref, "v3", "d"))
	if status != http.StatusInsufficientStorage {
		t.Fatalf("publish right after another, with 50 MiB free and min_free_bytes 100 MiB: %d %s — it was admitted against the free space measured before the previous upload", status, msg)
	}
	// Probes and scrapes in between don't look again.
	before := looks.Load()
	for range 10 {
		s.get("/readyz", "")
		s.get("/metrics", "")
	}
	if got := looks.Load() - before; got != 0 {
		t.Fatalf("20 probes and scrapes measured the volume %d more times", got)
	}
}

// TestStorageQuotas covers the optional caps: total bytes, bytes per
// namespace, and versions per pack.
func TestStorageQuotas(t *testing.T) {
	probe := newServer(t, nil)
	size := int64(len(buildPack(t, probe.ref("team/api:1.0.0"), "v1", "d")))
	build := func(s *testServer, name string) (pack.Reference, []byte) {
		ref := s.ref(name)
		return ref, buildPack(t, ref, "v1", "d")
	}

	t.Run("max_namespace_bytes", func(t *testing.T) {
		// Room for two packs per namespace, give or take.
		s := newServer(t, func(c *registry.Config) { c.MaxNamespaceBytes = registry.ByteSize(2*size + size/2) })
		for _, name := range []string{"team/a:1.0.0", "team/b:1.0.0"} {
			ref, tb := build(s, name)
			if status, msg := publishStatus(t, s, teamToken, ref, tb); status != http.StatusCreated {
				t.Fatalf("%s: %d %s", name, status, msg)
			}
		}
		ref, tb := build(s, "team/c:1.0.0")
		status, msg := publishStatus(t, s, teamToken, ref, tb)
		if status != http.StatusInsufficientStorage || !strings.Contains(msg, "max_namespace_bytes") || !strings.Contains(msg, `"team"`) {
			t.Fatalf("a third pack in a namespace with room for two: %d %q, want 507 naming the quota", status, msg)
		}
		if _, err := os.Stat(filepath.Join(s.storage, "v1", "packs", "team", "c")); !os.IsNotExist(err) {
			t.Fatalf("a publish over quota was stored: %v", err)
		}
		// Another namespace has its own allowance.
		ref, tb = build(s, "other/a:1.0.0")
		if status, msg := publishStatus(t, s, adminToken, ref, tb); status != http.StatusCreated {
			t.Fatalf("another namespace: %d %s", status, msg)
		}
		// Publishing what is already there is not a new use of space.
		ref, tb = build(s, "team/a:1.0.0")
		if status, msg := publishStatus(t, s, teamToken, ref, tb); status != http.StatusOK {
			t.Fatalf("unchanged re-publish in a full namespace: %d %s, want 200", status, msg)
		}
		if got := gauge(t, s, "mockly_registry_stored_bytes"); got < float64(3*size)-64 || got > float64(3*size)+64 {
			t.Errorf("mockly_registry_stored_bytes = %v, want about %d (three packs)", got, 3*size)
		}
		_, metrics := s.get("/metrics", "")
		if got := metricValue(string(metrics), `mockly_registry_publishes_total{result="quota"}`); got != 1 {
			t.Errorf(`publishes_total{result="quota"} = %v, want 1`, got)
		}
	})

	t.Run("max_storage_bytes", func(t *testing.T) {
		s := newServer(t, func(c *registry.Config) { c.MaxStorageBytes = registry.ByteSize(size + size/2) })
		ref, tb := build(s, "team/a:1.0.0")
		if status, msg := publishStatus(t, s, adminToken, ref, tb); status != http.StatusCreated {
			t.Fatalf("first: %d %s", status, msg)
		}
		ref, tb = build(s, "other/b:1.0.0")
		if status, msg := publishStatus(t, s, adminToken, ref, tb); status != http.StatusInsufficientStorage || !strings.Contains(msg, "max_storage_bytes") {
			t.Fatalf("a second pack in a registry with room for one: %d %q, want 507 naming the quota", status, msg)
		}
		// What is stored is measured again at startup.
		s.close()
		s2 := newServer(t, func(c *registry.Config) { c.Storage, c.MaxStorageBytes = s.storage, registry.ByteSize(size+size/2) })
		ref, tb = build(s2, "other/b:1.0.0")
		if status, _ := publishStatus(t, s2, adminToken, ref, tb); status != http.StatusInsufficientStorage {
			t.Fatalf("after a restart: %d, want 507", status)
		}
	})

	t.Run("max_versions_per_pack", func(t *testing.T) {
		s := newServer(t, func(c *registry.Config) { c.MaxVersionsPerPack = 2 })
		for _, name := range []string{"team/a:1.0.0", "team/a:1.0.1"} {
			ref, tb := build(s, name)
			if status, msg := publishStatus(t, s, adminToken, ref, tb); status != http.StatusCreated {
				t.Fatalf("%s: %d %s", name, status, msg)
			}
		}
		ref, tb := build(s, "team/a:1.0.2")
		status, msg := publishStatus(t, s, adminToken, ref, tb)
		if status != http.StatusBadRequest || !strings.Contains(msg, "max_versions_per_pack") {
			t.Fatalf("a third version of a pack capped at two: %d %q, want 400 naming the cap", status, msg)
		}
		if got := indexTags(t, s, "team/a"); len(got) != 2 {
			t.Fatalf("index after the refused version: %v", got)
		}
		ref, tb = build(s, "team/b:1.0.0")
		if status, msg := publishStatus(t, s, adminToken, ref, tb); status != http.StatusCreated {
			t.Fatalf("another pack: %d %s", status, msg)
		}
		ref, tb = build(s, "team/a:1.0.1")
		if status, msg := publishStatus(t, s, adminToken, ref, tb); status != http.StatusOK {
			t.Fatalf("unchanged re-publish of a pack at its cap: %d %s, want 200", status, msg)
		}
	})
}

// ── P7: robustness ──────────────────────────────────────────────────────

// TestStaleStagingFilesAreClearedAtStartup: whatever a crashed predecessor
// left in the staging directory is gone once the next server has started.
func TestStaleStagingFilesAreClearedAtStartup(t *testing.T) {
	dir := t.TempDir()
	staging := filepath.Join(dir, "_staging")
	if err := os.MkdirAll(filepath.Join(staging, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(staging, "upload-123"), strings.Repeat("x", 1<<16))
	write(t, filepath.Join(staging, "nested", "pull-456"), "y")
	newServer(t, func(c *registry.Config) { c.Storage = dir })
	entries, err := os.ReadDir(staging)
	if err != nil {
		t.Fatalf("the staging directory is gone: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("stale staging entries survived startup: %v", entries)
	}
	if fi, _ := os.Stat(staging); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
		t.Errorf("staging directory mode = %o, want 0700", fi.Mode().Perm())
	}
}

// dropFromIndex rewrites a pack's index.json without tag, as if the server
// had crashed after storing the version and before listing it.
func dropFromIndex(t *testing.T, storage, name, tag string) {
	t.Helper()
	p := filepath.Join(storage, "v1", "packs", filepath.FromSlash(name), "index.json")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var ix pack.Index
	if err := json.Unmarshal(data, &ix); err != nil {
		t.Fatal(err)
	}
	var kept []pack.IndexVersion
	for _, v := range ix.Versions {
		if v.Tag != tag {
			kept = append(kept, v)
		}
	}
	if len(kept) == len(ix.Versions) {
		t.Fatalf("%s is not in the index of %s", tag, name)
	}
	ix.Versions, ix.Latest = kept, kept[len(kept)-1].Tag
	out, err := json.Marshal(ix)
	if err != nil {
		t.Fatal(err)
	}
	write(t, p, string(out))
}

// TestDamagedIndexIsRepaired: an index.json that is empty, truncated or
// otherwise unreadable no longer fails every read of and every publish to
// the pack: it is rebuilt from the version directories — at startup, by the
// next read that finds it visibly damaged, and by the next publish.
func TestDamagedIndexIsRepaired(t *testing.T) {
	seed := func(t *testing.T) (*testServer, string) {
		s := newServer(t, nil)
		s.publish("team/api:1.0.0", "v1")
		s.publish("team/api:1.1.0", "v2")
		return s, filepath.Join(s.storage, "v1", "packs", "team", "api", "index.json")
	}
	want := "1.0.0 1.1.0"

	for name, damage := range map[string]string{
		"empty":     "",
		"truncated": `{"schema_version":1,"name":"team/api","latest":"1.1.0","versions":[{"tag":"1.0.0","publi`,
		"garbage":   "\x00\x00\x00\x00 not json at all",
	} {
		t.Run("at startup/"+name, func(t *testing.T) {
			s, index := seed(t)
			s.close()
			write(t, index, damage)
			var logs syncBuffer
			s2 := newServerLogging(t, func(c *registry.Config) { c.Storage, c.LogFormat = s.storage, "json" }, &logs)
			if got := strings.Join(indexTags(t, s2, "team/api"), " "); got != want {
				t.Fatalf("index after a restart = %q, want %q", got, want)
			}
			if !strings.Contains(logs.String(), `"msg":"reconciled pack"`) || !strings.Contains(logs.String(), `"pack":"team/api"`) {
				t.Errorf("the repair was not logged:\n%s", logs.String())
			}
			if got := search(t, s2, "q=api"); got.Total != 1 || got.Results[0].Versions != 2 {
				t.Errorf("search after the repair: %+v", got)
			}
		})
		t.Run("while running, next read/"+name, func(t *testing.T) {
			s, index := seed(t)
			write(t, index, damage)
			if got := strings.Join(indexTags(t, s, "team/api"), " "); got != want {
				t.Fatalf("index read after it was damaged = %q, want %q", got, want)
			}
			if _, _, err := install(t, s.ref("team/api"), ""); err != nil {
				t.Fatalf("installing from the repaired pack: %v", err)
			}
		})
		t.Run("while running, next publish/"+name, func(t *testing.T) {
			s, index := seed(t)
			write(t, index, damage)
			ref := s.ref("team/api:1.2.0")
			if status, msg := publishStatus(t, s, adminToken, ref, buildPack(t, ref, "v3", "d")); status != http.StatusCreated {
				t.Fatalf("publish to a pack with a damaged index: %d %s, want 201", status, msg)
			}
			if got := strings.Join(indexTags(t, s, "team/api"), " "); got != want+" 1.2.0" {
				t.Fatalf("index after the publish = %q", got)
			}
		})
	}

	// A well-formed index is served as it is, byte for byte, with no
	// repair: the check on the read path is two one-byte reads.
	s, index := seed(t)
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	_, body := s.get("/v1/packs/team/api/index.json", "")
	if string(body) != string(before) {
		t.Fatal("a healthy index.json is not served byte for byte")
	}
}

// TestOrphanedVersionIsIndexed: a version directory the index doesn't list
// (a crash between storing it and rewriting the index) is listed after the
// next startup, and by the next publish to the pack.
func TestOrphanedVersionIsIndexed(t *testing.T) {
	t.Run("at startup", func(t *testing.T) {
		s := newServer(t, nil)
		s.publish("team/api:1.0.0", "v1")
		s.publish("team/api:1.1.0", "v2")
		s.close()
		dropFromIndex(t, s.storage, "team/api", "1.1.0")
		s2 := newServer(t, func(c *registry.Config) { c.Storage = s.storage })
		if got := strings.Join(indexTags(t, s2, "team/api"), " "); got != "1.0.0 1.1.0" {
			t.Fatalf("index after a restart = %q, want the orphaned 1.1.0 back", got)
		}
		if got := search(t, s2, "q=api"); got.Total != 1 || got.Results[0].Latest != "1.1.0" {
			t.Errorf("search after the restart: %+v", got)
		}
		if _, _, err := install(t, s2.ref("team/api:1.1.0"), ""); err != nil {
			t.Fatalf("installing the recovered version: %v", err)
		}
	})
	t.Run("at the next publish", func(t *testing.T) {
		s := newServer(t, nil)
		s.publish("team/api:1.0.0", "v1")
		s.publish("team/api:1.1.0", "v2")
		dropFromIndex(t, s.storage, "team/api", "1.1.0")
		s.publish("team/api:1.2.0", "v3")
		if got := strings.Join(indexTags(t, s, "team/api"), " "); got != "1.0.0 1.1.0 1.2.0" {
			t.Fatalf("index after the next publish = %q, want the orphaned 1.1.0 back", got)
		}
		if got := search(t, s, "q=api"); got.Total != 1 || got.Results[0].Versions != 3 {
			t.Errorf("search after the publish: %+v", got)
		}
	})
	t.Run("re-publishing the orphan itself", func(t *testing.T) {
		s := newServer(t, nil)
		s.publish("team/api:1.0.0", "v1")
		ref := s.publish("team/api:1.1.0", "v2")
		dropFromIndex(t, s.storage, "team/api", "1.1.0")
		updates := s.srv.SummaryUpdates()
		// The bytes are already there, the listing is not: that is a change
		// (201), and search hears about it.
		if status, msg := publishStatus(t, s, adminToken, ref, buildPack(t, ref, "v2", "d")); status != http.StatusCreated {
			t.Fatalf("re-publishing an unlisted version: %d %s, want 201", status, msg)
		}
		if got := s.srv.SummaryUpdates() - updates; got != 1 {
			t.Errorf("the repair refreshed search entries %d times, want 1", got)
		}
		if got := search(t, s, "q=api"); got.Total != 1 || got.Results[0].Latest != "1.1.0" {
			t.Errorf("search after the repair: %+v", got)
		}
	})
}

// TestIndexCapIsTheClientsProblem: a pack whose index.json has reached the
// size clients will read can't take another version, and saying so is a
// 400, not a 500.
func TestIndexCapIsTheClientsProblem(t *testing.T) {
	s := newServer(t, nil)
	s.publish("team/api:1.0.0", "v1")
	s.close()
	// Fill the index to just under 4 MiB with versions that are listed but
	// not stored (which a reconcile keeps: the entry is the only record of
	// what the tag was published with).
	index := filepath.Join(s.storage, "v1", "packs", "team", "api", "index.json")
	var ix pack.Index
	data, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &ix); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("ab", 32)
	for i := 0; ; i++ {
		ix.Versions = append(ix.Versions, pack.IndexVersion{Tag: fmt.Sprintf("0.%d.0", i+1), PublishedAt: time.Unix(int64(i), 0).UTC(), SHA256: digest})
		if i%2000 == 0 {
			if out, _ := pack.MarshalIndex(&ix); len(out) > (4<<20)-(64<<10) {
				break
			}
		}
	}
	// Trim back to the largest index that still fits.
	for {
		out, err := pack.MarshalIndex(&ix)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) <= 4<<20 {
			write(t, index, string(out))
			break
		}
		ix.Versions = ix.Versions[:len(ix.Versions)-100]
	}
	var logs syncBuffer
	s2 := newServerLogging(t, func(c *registry.Config) { c.Storage, c.LogFormat = s.storage, "json" }, &logs)
	ref := s2.ref("team/api:2.0.0")
	var status int
	var msg string
	for i := 0; i < 300; i++ { // each accepted version brings the index closer to its cap
		ref = s2.ref(fmt.Sprintf("team/api:2.%d.0", i))
		if status, msg = publishStatus(t, s2, adminToken, ref, buildPack(t, ref, "v", "d")); status != http.StatusCreated {
			break
		}
	}
	if status != http.StatusBadRequest || !strings.Contains(msg, "too many versions") {
		t.Fatalf("publishing to a pack whose index is full: %d %q, want 400 saying it has too many versions", status, msg)
	}
	if strings.Contains(logs.String(), `"status":500`) {
		t.Errorf("the index cap produced a 500:\n%s", grepLines(logs.String(), `"status":500`))
	}
	if _, err := os.Stat(filepath.Join(s.storage, "v1", "packs", "team", "api", ref.Tag)); !os.IsNotExist(err) {
		t.Errorf("the refused version was stored: %v", err)
	}
	// The pack is still readable.
	if resp, _ := s2.get("/v1/packs/team/api/1.0.0/manifest.json", ""); resp.StatusCode != http.StatusOK {
		t.Errorf("reading a version of the full pack: %s", resp.Status)
	}
}

// TestOverlongNamesAreNotServerErrors is the regression test for anonymous
// GETs with over-long path segments producing 500s and ERROR log lines: the
// reference grammar caps a segment at 128 characters (404 on the read path,
// 400 for a publish), and a name the filesystem itself refuses is a 404
// whatever the grammar says.
func TestOverlongNamesAreNotServerErrors(t *testing.T) {
	var logs syncBuffer
	s := newServerLogging(t, func(c *registry.Config) { c.LogFormat = "json" }, &logs)
	s.publish("team/api:1.0.0", "v1")
	long := strings.Repeat("a", 300)
	for _, p := range []string{
		"/v1/packs/" + long + "/api/index.json",
		"/v1/packs/team/" + long + "/index.json",
		"/v1/packs/team/" + long + "/1.0.0/manifest.json",
		"/v1/packs/team/api/1.0.0-" + long + "/pack.tar.gz",
		"/v1/packs/team/api/1.0.0+" + long + "/pack.tar.gz",
		"/v1/packs/" + strings.Repeat("a", 129) + "/api/index.json",
	} {
		resp, body := s.get(p, "")
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET with an over-long segment (%d bytes of path): %s, want 404", len(p), resp.Status)
		}
		if msg := errorBody(t, resp, body); len(msg) > 400 {
			t.Errorf("the error message echoes %d bytes back", len(msg))
		}
	}
	resp, body := s.do(http.MethodPut, "/v1/packs/team/"+long+"/1.0.0", strings.NewReader("x"), map[string]string{"Authorization": "Bearer " + adminToken})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("PUT with an over-long name: %s, want 400", resp.Status)
	}
	errorBody(t, resp, body)

	// The safety net below the grammar: a path the filesystem can't hold.
	for _, p := range []string{
		filepath.Join(s.storage, "v1", "packs", "team", strings.Repeat("b", 300), "index.json"),
		filepath.Join(s.storage, "v1", "packs", "team", "api", "index.json", "below-a-file"),
		filepath.Join(s.storage, "v1", "packs", "team", "api"), // a directory
	} {
		rec := httptest.NewRecorder()
		s.srv.ServeFile(rec, httptest.NewRequest(http.MethodGet, "/x", nil), p)
		if rec.Code != http.StatusNotFound {
			t.Errorf("serving %d bytes of path the filesystem refuses: %d, want 404", len(p), rec.Code)
		}
	}
	if strings.Contains(logs.String(), `"level":"ERROR"`) || strings.Contains(logs.String(), `"status":500`) {
		t.Errorf("over-long names produced server errors:\n%s", grepLines(logs.String(), "ERROR"))
	}
}

// TestListenAddressesAreComparedResolved: ":5720" and "0.0.0.0:5720" are the
// same socket, and saying so at validation beats failing to bind later.
func TestListenAddressesAreComparedResolved(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{":5720", ":5720", true},
		{":5720", "0.0.0.0:5720", true},
		{"0.0.0.0:5720", ":5720", true},
		{"[::]:5720", ":5720", true},
		{"127.0.0.1:5720", ":5720", true},
		{"127.0.0.1:5720", "127.0.0.1:05720", true},
		{"localhost:5720", "127.0.0.1:5720", true},
		{"127.0.0.1:5720", "127.0.0.2:5720", false},
		{":5720", ":5721", false},
		{"127.0.0.1:0", "127.0.0.1:0", false},
	} {
		got, err := registry.SameListenAddr(tc.a, tc.b)
		if err != nil || got != tc.same {
			t.Errorf("SameListenAddr(%q, %q) = %v, %v; want %v", tc.a, tc.b, got, err, tc.same)
		}
	}
	for _, tc := range []struct{ listen, metrics string }{
		{":5720", "0.0.0.0:5720"}, {"0.0.0.0:5720", ":5720"}, {"", ":5000"}, {":5720", ":5720"},
	} {
		err := (&registry.Config{Storage: t.TempDir(), Listen: tc.listen, MetricsListen: tc.metrics}).Validate()
		if err == nil || !strings.Contains(err.Error(), "metrics_listen") || !strings.Contains(err.Error(), "same address") {
			t.Errorf("listen %q with metrics_listen %q: err = %v, want a validation error", tc.listen, tc.metrics, err)
		}
	}
	for _, metrics := range []string{"", "main", ":9090", "127.0.0.1:0"} {
		if err := (&registry.Config{Storage: t.TempDir(), Listen: ":5000", MetricsListen: metrics}).Validate(); err != nil {
			t.Errorf("metrics_listen %q: %v", metrics, err)
		}
	}
	if err := (&registry.Config{Storage: t.TempDir(), MetricsListen: "not an address"}).Validate(); err == nil {
		t.Error("an unparseable metrics_listen was accepted")
	}
}

func TestByteSizes(t *testing.T) {
	for in, want := range map[string]registry.ByteSize{
		"0": 0, "-1": -1, "1024": 1024, "16Ki": 16 << 10, "256Mi": 256 << 20, "256MiB": 256 << 20, "2Gi": 2 << 30,
		"10G": 10e9, "10GB": 10e9, "5M": 5e6, "3K": 3000, "7B": 7, " 64 Mi ": 64 << 20,
	} {
		if got, err := registry.ParseByteSize(in); err != nil || got != want {
			t.Errorf("ParseByteSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "Mi", "1.5Gi", "ten", "-1Mi", "99999999999Gi", "1 KiBs"} {
		if got, err := registry.ParseByteSize(in); err == nil {
			t.Errorf("ParseByteSize(%q) = %d, want an error", in, got)
		}
	}
	file := filepath.Join(t.TempDir(), "registry.yaml")
	write(t, file, "storage: /x\nmin_free_bytes: 1Gi\nmax_storage_bytes: 5000000\nmin_transfer_rate: -1\nmax_namespace_bytes: \"2G\"\n")
	cfg, err := registry.LoadConfig(file)
	if err != nil || cfg.MinFreeBytes != 1<<30 || cfg.MaxStorageBytes != 5_000_000 || cfg.MinTransferRate != -1 || cfg.MaxNamespaceBytes != 2e9 {
		t.Fatalf("LoadConfig = %+v, %v", cfg, err)
	}
	write(t, file, "storage: /x\nmin_free_bytes: lots\n")
	if _, err := registry.LoadConfig(file); err == nil || !strings.Contains(err.Error(), "lots") {
		t.Fatalf("a nonsense size: err = %v", err)
	}
}

// ── P8: response hygiene ────────────────────────────────────────────────

// TestResponseHeaders: every response says its content type is not to be
// second-guessed, tarballs are downloads, and immutable files are cached
// publicly only on a public registry.
func TestResponseHeaders(t *testing.T) {
	s := newServer(t, nil)
	s.publish("team/api:1.0.0", "v1")
	for _, tc := range []struct{ method, path, token string }{
		{http.MethodGet, "/healthz", ""},
		{http.MethodGet, "/readyz", ""},
		{http.MethodGet, "/metrics", ""},
		{http.MethodGet, "/v1/search?q=<script>alert(1)</script>", ""},
		{http.MethodGet, "/v1/packs/team/api/index.json", ""},
		{http.MethodGet, "/v1/packs/team/api/1.0.0/manifest.json", ""},
		{http.MethodGet, "/v1/packs/team/api/1.0.0/pack.tar.gz", ""},
		{http.MethodGet, "/v1/packs/team/<script>/index.json", ""},
		{http.MethodGet, "/v1/packs/team/nope/index.json", ""},
		{http.MethodGet, "/nope/<script>", ""},
		{http.MethodPost, "/v1/search", ""},
		{http.MethodGet, "/v1/auth/whoami", ""},
		{http.MethodGet, "/v1/auth/whoami", adminToken},
		{http.MethodPut, "/v1/packs/team/api/1.0.0", ""},
		{http.MethodPut, "/v1/packs/team/api/<script>", adminToken},
	} {
		headers := map[string]string{}
		if tc.token != "" {
			headers["Authorization"] = "Bearer " + tc.token
		}
		resp, body := s.do(tc.method, tc.path, nil, headers)
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s %s (%s): X-Content-Type-Options = %q, want nosniff", tc.method, tc.path, resp.Status, got)
		}
		ct := resp.Header.Get("Content-Type")
		if ct == "" || strings.HasPrefix(ct, "text/html") {
			t.Errorf("%s %s (%s): Content-Type = %q", tc.method, tc.path, resp.Status, ct)
		}
		// Nothing a request said comes back in a response a browser would
		// render: errors are JSON, with the text escaped.
		if strings.Contains(string(body), "<script>") {
			t.Errorf("%s %s (%s): the response reflects the request unescaped: %s", tc.method, tc.path, resp.Status, body)
		}
	}
	resp, _ := s.get("/v1/packs/team/api/1.0.0/pack.tar.gz", "")
	if got := resp.Header.Get("Content-Disposition"); got != `attachment; filename="team-api-1.0.0.tar.gz"` {
		t.Errorf("tarball Content-Disposition = %q", got)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/gzip" {
		t.Errorf("tarball Content-Type = %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("tarball Cache-Control on a public registry = %q", got)
	}
	resp, _ = s.get("/v1/packs/team/api/1.0.0/manifest.json", "")
	if got := resp.Header.Get("Content-Disposition"); got != "" {
		t.Errorf("manifest.json Content-Disposition = %q, want none", got)
	}
	if resp, _ := s.get("/v1/packs/team/api/index.json", ""); resp.Header.Get("Cache-Control") != "no-cache" {
		t.Errorf("index.json Cache-Control = %q, want no-cache", resp.Header.Get("Cache-Control"))
	}
	// No error is cacheable, whatever the handler meant to cache on success.
	for _, p := range []string{"/v1/packs/team/nope/index.json", "/v1/packs/team/api/9.9.9/" + pack.TarballName, "/v1/packs/team/api/1.0.0/other.json"} {
		if resp, _ := s.get(p, ""); resp.StatusCode != http.StatusNotFound || resp.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %s with Cache-Control %q, want 404 and no-store", p, resp.Status, resp.Header.Get("Cache-Control"))
		}
	}

	// On a private registry what was read with a token must not land in a
	// shared cache.
	private := newServer(t, func(c *registry.Config) { c.Private = true })
	private.publish("team/api:1.0.0", "v1")
	for _, file := range []string{"manifest.json", "info.json", "pack.tar.gz"} {
		resp, _ := private.get("/v1/packs/team/api/1.0.0/"+file, readToken)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("private read of %s: %s", file, resp.Status)
		}
		if got := resp.Header.Get("Cache-Control"); got != "private, max-age=31536000, immutable" {
			t.Errorf("%s Cache-Control on a private registry = %q, want private", file, got)
		}
	}
}

// TestMetricsAreNotPublicByDefault: unless asked to, the registry does not
// serve /metrics on the listener that is exposed with the API.
func TestMetricsAreNotPublicByDefault(t *testing.T) {
	for name, tc := range map[string]struct {
		metricsListen string
		onMain        bool
	}{
		"unset":               {"", false},
		"a separate listener": {"127.0.0.1:0", false},
		"main":                {"main", true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer(t, func(c *registry.Config) { c.MetricsListen = tc.metricsListen })
			resp, body := s.get("/metrics", "")
			if tc.onMain {
				if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "mockly_registry_storage_ready 1") {
					t.Fatalf("GET /metrics with metrics_listen: main: %s", resp.Status)
				}
				return
			}
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("GET /metrics on the main listener with metrics_listen %q: %s, want 404", tc.metricsListen, resp.Status)
			}
			errorBody(t, resp, body)
		})
	}
}

// TestOpsListener: the separate metrics listener serves /metrics and the two
// probes — and nothing of the registry.
func TestOpsListener(t *testing.T) {
	s := newServer(t, func(c *registry.Config) { c.MetricsListen = "127.0.0.1:0" })
	s.publish("team/api:1.0.0", "v1")
	ops := httptest.NewServer(s.srv.OpsHandler())
	defer ops.Close()
	get := func(path string) (*http.Response, string) {
		t.Helper()
		resp, err := http.Get(ops.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() //nolint:errcheck
		var sb strings.Builder
		if _, err := fmt.Fprint(&sb, readAll(t, resp)); err != nil {
			t.Fatal(err)
		}
		return resp, sb.String()
	}
	if resp, body := get("/metrics"); resp.StatusCode != http.StatusOK || !strings.Contains(body, `mockly_registry_publishes_total{result="created"} 1`) {
		t.Fatalf("ops /metrics: %s", resp.Status)
	}
	if resp, body := get("/healthz"); resp.StatusCode != http.StatusOK || body != "ok\n" {
		t.Fatalf("ops /healthz: %s %q", resp.Status, body)
	}
	if resp, body := get("/readyz"); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"status":"ready"`) || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("ops /readyz: %s %q", resp.Status, body)
	}
	for _, p := range []string{"/v1/search", "/v1/packs/team/api/index.json", "/v1/auth/whoami"} {
		if resp, _ := get(p); resp.StatusCode != http.StatusNotFound {
			t.Errorf("ops %s: %s, want 404", p, resp.Status)
		}
	}
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	var sb strings.Builder
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			return sb.String()
		}
	}
}

// ── the storage lock, across processes ──────────────────────────────────

// lockHelperEnv makes the test binary act as a second registry process: it
// tries to start a server on the storage directory the variable names and
// reports the outcome on stdout (see TestMain).
const lockHelperEnv = "MOCKLY_REGISTRY_TEST_LOCK_HELPER"

func lockHelperMain(storage string) {
	srv, err := registry.New(registry.Config{Storage: storage}, nil)
	if err != nil {
		fmt.Println("REFUSED:", err)
		return
	}
	srv.Close()
	fmt.Println("STARTED")
}

// TestStorageLockExcludesASecondProcess is the cross-process version of
// TestStorageLockExcludesASecondServer: within one process the lock is also
// tracked in memory, so only a second process proves the lock on the file.
// The helper has ten seconds; a lock that excludes nobody fails here at
// once instead of hanging anything.
func TestStorageLockExcludesASecondProcess(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("re-executes the test binary")
	}
	s := newServer(t, nil)
	run := func() string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
		cmd.Env = append(os.Environ(), lockHelperEnv+"="+s.storage)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("the helper process failed: %v\n%s", err, out)
		}
		return string(out)
	}
	if out := run(); !strings.HasPrefix(out, "REFUSED:") || !strings.Contains(out, "in use by another registry process") {
		t.Fatalf("a second process on storage that is in use: %q, want it refused", out)
	}
	s.close()
	if out := run(); !strings.HasPrefix(out, "STARTED") {
		t.Fatalf("a second process once the storage is released: %q, want it to start", out)
	}
}

// TestStartupLogsACorrectedDigest: an index entry stating another tarball
// digest than the version's pack.tar.gz is corrected at startup (Reconcile's
// Corrected) and logged at error level with its count, like a missing
// version: the storage was changed behind the registry's back.
func TestStartupLogsACorrectedDigest(t *testing.T) {
	s := newServer(t, nil)
	s.publish("team/api:1.0.0", "v1")
	s.close()
	index := filepath.Join(s.storage, "v1", "packs", "team", "api", "index.json")
	data, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	var ix pack.Index
	if err := json.Unmarshal(data, &ix); err != nil {
		t.Fatal(err)
	}
	right := ix.Versions[0].SHA256
	ix.Versions[0].SHA256 = strings.Repeat("e", 64)
	out, err := json.Marshal(ix)
	if err != nil {
		t.Fatal(err)
	}
	write(t, index, string(out))

	var logs syncBuffer
	s2 := newServerLogging(t, func(c *registry.Config) { c.Storage, c.LogFormat = s.storage, "json" }, &logs)
	for _, want := range []string{`"level":"ERROR"`, `"msg":"reconciled pack"`, `"pack":"team/api"`, `"corrected":1`, "corrected the digest listed for 1.0.0"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the startup log has no %s:\n%s", want, logs.String())
		}
	}
	resp, body := s2.get("/v1/packs/team/api/index.json", "")
	if resp.StatusCode != 200 || !strings.Contains(string(body), right) {
		t.Fatalf("index after the restart: %s %s", resp.Status, body)
	}
}

// TestStartupRefusesADamagedTarball: a pack.tar.gz replaced behind the
// registry's back (manifest.json intact) is logged at error level as
// damaged, the index keeps the published digest, and the tarball is not
// served: bytes that don't match the manifest never leave the registry.
func TestStartupRefusesADamagedTarball(t *testing.T) {
	s := newServer(t, nil)
	s.publish("team/api:1.0.0", "v1")
	other := newServer(t, nil)
	other.publish("team/api:1.0.0", "v2")
	other.close()
	s.close()
	before := readFileT(t, filepath.Join(s.storage, "v1", "packs", "team", "api", "index.json"))
	replacement := readFileT(t, filepath.Join(other.storage, "v1", "packs", "team", "api", "1.0.0", pack.TarballName))
	write(t, filepath.Join(s.storage, "v1", "packs", "team", "api", "1.0.0", pack.TarballName), replacement)

	var logs syncBuffer
	s2 := newServerLogging(t, func(c *registry.Config) { c.Storage, c.LogFormat = s.storage, "json" }, &logs)
	for _, want := range []string{`"level":"ERROR"`, `"msg":"reconciled pack"`, `"pack":"team/api"`, `"damaged":1`, `"corrected":0`} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the startup log has no %s:\n%s", want, logs.String())
		}
	}
	if resp, body := s2.get("/v1/packs/team/api/index.json", ""); resp.StatusCode != 200 || string(body) != before {
		t.Fatalf("index after the restart: %s %s, want it unchanged", resp.Status, body)
	}
	resp, body := s2.get("/v1/packs/team/api/1.0.0/"+pack.TarballName, "")
	if resp.StatusCode < 500 || string(body) == replacement {
		t.Fatalf("the damaged tarball: %s, want a 5xx and none of its bytes", resp.Status)
	}
	// Not the immutable header of a version file: a shared cache would keep
	// answering the 500 for a year after the version is repaired.
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("the damaged tarball's %s has Cache-Control %q, want no-store", resp.Status, got)
	}
}

// TestRepairCountsTheRestoredTarballOnce: the damaged file a reconcile
// counted is replaced, not added to: after a repair the stored bytes (what
// max_storage_bytes and max_namespace_bytes limit) are the published
// tarball's size, whether the damaged file was larger or smaller, and a
// namespace quota with room for that alone does not refuse the repair.
func TestRepairCountsTheRestoredTarballOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(original string) string
	}{
		{"larger", func(o string) string { return o + strings.Repeat("x", 4096) }},
		{"smaller", func(o string) string { return o[:len(o)/2] }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newServer(t, nil)
			s.publish("team/api:1.0.0", "v1")
			s.close()
			tarball := filepath.Join(s.storage, "v1", "packs", "team", "api", "1.0.0", pack.TarballName)
			original := readFileT(t, tarball)
			damaged := tc.damage(original)
			write(t, tarball, damaged)

			// Room for the larger of the two files, not for both.
			quota := max(len(original), len(damaged)) + 16
			s2 := newServer(t, func(c *registry.Config) { c.Storage, c.MaxNamespaceBytes = s.storage, registry.ByteSize(quota) })
			stored := func() float64 {
				_, body := s2.get("/metrics", "")
				return metricValue(string(body), "mockly_registry_stored_bytes")
			}
			if got := stored(); got != float64(len(damaged)) {
				t.Fatalf("stored bytes before the repair = %v, want the damaged file's %d", got, len(damaged))
			}
			resp, body := s2.do(http.MethodPut, "/v1/packs/team/api/1.0.0", strings.NewReader(original), map[string]string{"Authorization": "Bearer " + adminToken})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("the repair: %s %s, want 200", resp.Status, body)
			}
			if got := stored(); got != float64(len(original)) {
				t.Fatalf("stored bytes after the repair = %v, want the published tarball's %d", got, len(original))
			}
		})
	}
}

// TestRepublishRepairsADamagedTarball: re-publishing a damaged version's
// published bytes (the digest the index records) puts the tarball back —
// 200, under the pack's lock, served again from then on — while any other
// bytes for it are still a 409. The index and manifest are untouched.
func TestRepublishRepairsADamagedTarball(t *testing.T) {
	s := newServer(t, nil)
	s.publish("team/api:1.0.0", "v1")
	other := newServer(t, nil)
	other.publish("team/api:1.0.0", "v2")
	other.close()
	s.close()
	verDir := filepath.Join(s.storage, "v1", "packs", "team", "api", "1.0.0")
	original := readFileT(t, filepath.Join(verDir, pack.TarballName))
	indexBefore := readFileT(t, filepath.Join(s.storage, "v1", "packs", "team", "api", "index.json"))
	manifestBefore := readFileT(t, filepath.Join(verDir, "manifest.json"))
	replacement := readFileT(t, filepath.Join(other.storage, "v1", "packs", "team", "api", "1.0.0", pack.TarballName))
	write(t, filepath.Join(verDir, pack.TarballName), replacement)

	var logs syncBuffer
	s2 := newServerLogging(t, func(c *registry.Config) { c.Storage, c.LogFormat = s.storage, "json" }, &logs)
	put := func(tarball string) (*http.Response, []byte) {
		return s2.do(http.MethodPut, "/v1/packs/team/api/1.0.0", strings.NewReader(tarball), map[string]string{"Authorization": "Bearer " + adminToken})
	}
	if resp, body := s2.get("/v1/packs/team/api/1.0.0/"+pack.TarballName, ""); resp.StatusCode < 500 {
		t.Fatalf("the damaged tarball before the repair: %s %.200s", resp.Status, body)
	}
	// The damaged bytes themselves, then a valid pack built for 1.0.0 with
	// other content: neither is the published version.
	if resp, body := put(replacement); resp.StatusCode != http.StatusConflict {
		t.Fatalf("publishing the damaged bytes: %s %s, want 409", resp.Status, body)
	}
	if got := readFileT(t, filepath.Join(verDir, pack.TarballName)); got != replacement {
		t.Fatal("a refused publish changed the stored tarball")
	}

	resp, body := put(original)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("re-publishing the published bytes: %s %s, want 200", resp.Status, body)
	}
	if string(body) != manifestBefore {
		t.Fatalf("the repair answered %s, want the stored manifest", body)
	}
	resp, body = s2.get("/v1/packs/team/api/1.0.0/"+pack.TarballName, "")
	if resp.StatusCode != 200 || string(body) != original {
		t.Fatalf("the tarball after the repair: %s, want 200 and the published bytes", resp.Status)
	}
	if got := readFileT(t, filepath.Join(s.storage, "v1", "packs", "team", "api", "index.json")); got != indexBefore {
		t.Fatalf("the repair changed index.json:\n%s\nwas\n%s", got, indexBefore)
	}
	if !strings.Contains(logs.String(), `"msg":"repaired damaged version"`) {
		t.Errorf("no repaired damaged version line in the log:\n%s", logs.String())
	}
	if resp, body := s2.get("/metrics", ""); !strings.Contains(string(body), `mockly_registry_publishes_total{result="repaired"} 1`) {
		t.Errorf("metrics (%s) lack the repaired publish:\n%.2000s", resp.Status, body)
	}
	// Once repaired, it is a version like any other: the same bytes are a
	// no-op, other bytes a conflict.
	if resp, body := put(original); resp.StatusCode != http.StatusOK {
		t.Fatalf("re-publishing after the repair: %s %s", resp.Status, body)
	}
	if resp, body := put(replacement); resp.StatusCode != http.StatusConflict {
		t.Fatalf("publishing other bytes after the repair: %s %s, want 409", resp.Status, body)
	}
}

func readFileT(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
