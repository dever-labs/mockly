package registry_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

// withAdmin makes the test server's "admin" token an admin token.
func withAdmin(c *registry.Config) {
	for i := range c.Tokens {
		if c.Tokens[i].Name == "admin" {
			c.Tokens[i].Admin = true
		}
	}
}

func (s *testServer) index(refStr string) *pack.Index {
	s.t.Helper()
	ix, err := s.client("").FetchIndex(context.Background(), s.ref(refStr))
	if err != nil {
		s.t.Fatalf("index of %s: %v", refStr, err)
	}
	return ix
}

func TestYankUnyankAndLatest(t *testing.T) {
	var logs syncBuffer
	s := newServerLogging(t, withAdmin, &logs)
	s.publish("team/api:1.0.0", "v1")
	s.publish("team/api:1.1.0", "v2")
	ctx := context.Background()
	c := s.client(teamToken)

	res, err := c.Yank(ctx, s.ref("team/api:1.1.0"), "broken refunds")
	if err != nil || !res.Changed {
		t.Fatalf("yank: %+v %v", res, err)
	}
	ix := s.index("team/api")
	if v := ix.Find("1.1.0"); ix.Latest != "1.0.0" || v == nil || !v.Yanked || v.YankedReason != "broken refunds" || v.Removed {
		t.Fatalf("index after yank: latest %q, %+v", ix.Latest, v)
	}
	// Idempotent.
	if res, err := c.Yank(ctx, s.ref("team/api:1.1.0"), "broken refunds"); err != nil || res.Changed {
		t.Errorf("yank again: %+v %v", res, err)
	}
	// The yanked version's files are still served: exact pins keep working.
	if resp, _ := s.get("/v1/packs/team/api/1.1.0/pack.tar.gz", ""); resp.StatusCode != http.StatusOK {
		t.Errorf("tarball of a yanked version: %d", resp.StatusCode)
	}
	// Search shows the latest that isn't yanked.
	if _, body := s.get("/v1/search?q=api", ""); !strings.Contains(string(body), `"latest":"1.0.0"`) {
		t.Errorf("search after yank: %s", body)
	}
	if res, err := c.Unyank(ctx, s.ref("team/api:1.1.0")); err != nil || !res.Changed {
		t.Fatalf("unyank: %+v %v", res, err)
	}
	if ix := s.index("team/api"); ix.Latest != "1.1.0" || ix.Find("1.1.0").Yanked {
		t.Errorf("index after unyank: %+v", ix)
	}
	if res, err := c.Unyank(ctx, s.ref("team/api:1.1.0")); err != nil || res.Changed {
		t.Errorf("unyank again: %+v %v", res, err)
	}
	if !strings.Contains(logs.String(), "msg=audit action=yank pack=team/api tag=1.1.0 token=team") || !strings.Contains(logs.String(), "action=unyank") {
		t.Errorf("no audit lines:\n%s", logs.String())
	}
	m := gatherMetrics(t, s.srv)
	if metricValue(m, `mockly_registry_pack_actions_total{action="yank",outcome="changed"}`) != 1 ||
		metricValue(m, `mockly_registry_pack_actions_total{action="yank",outcome="unchanged"}`) != 1 {
		t.Errorf("pack action metrics:\n%s", m)
	}
}

func TestPackActionAuth(t *testing.T) {
	s := newServer(t, withAdmin)
	s.publish("team/api:1.0.0", "v1")
	s.publish("other/api:1.0.0", "v1")
	for _, c := range []struct {
		method, path, token string
		want                int
	}{
		{http.MethodPut, "/v1/packs/team/api/1.0.0/yank", "", 401},
		{http.MethodPut, "/v1/packs/team/api/1.0.0/yank", "bogus", 401},
		{http.MethodPut, "/v1/packs/team/api/1.0.0/yank", readToken, 403},
		{http.MethodPut, "/v1/packs/other/api/1.0.0/yank", teamToken, 403},
		{http.MethodPut, "/v1/packs/team/api/1.0.0/yank", teamToken, 200},
		{http.MethodDelete, "/v1/packs/team/api/1.0.0/yank", teamToken, 200},
		{http.MethodPut, "/v1/packs/team/api/_deprecation", teamToken, 200},
		{http.MethodPut, "/v1/packs/other/api/_deprecation", teamToken, 403},
		{http.MethodDelete, "/v1/packs/team/api/_deprecation", teamToken, 200},
		{http.MethodPut, "/v1/packs/team/api/9.9.9/yank", teamToken, 404},
		{http.MethodPut, "/v1/packs/team/nope/1.0.0/yank", teamToken, 404},
		{http.MethodPut, "/v1/packs/team/api/^1.0.0/yank", teamToken, 400},
		// Removing takes an admin token, whatever its publish scope.
		{http.MethodDelete, "/v1/packs/team/api/1.0.0", teamToken, 403},
		{http.MethodDelete, "/v1/packs/other/api/1.0.0", adminToken, 200},
	} {
		h := map[string]string{"Content-Type": "application/json"}
		if c.token != "" {
			h["Authorization"] = "Bearer " + c.token
		}
		body := `{"reason":"why"}`
		if strings.HasSuffix(c.path, "_deprecation") && c.method == http.MethodPut {
			body = `{"message":"use team/api2"}`
		}
		if c.method == http.MethodDelete && !strings.HasSuffix(c.path, "/1.0.0") {
			body = ""
		}
		resp, data := s.do(c.method, c.path, strings.NewReader(body), h)
		if resp.StatusCode != c.want {
			t.Errorf("%s %s with %q: %d %s, want %d", c.method, c.path, c.token, resp.StatusCode, data, c.want)
		}
	}
}

func TestPackActionValidation(t *testing.T) {
	s := newServer(t, withAdmin)
	s.publish("team/api:1.0.0", "v1")
	for _, c := range []struct {
		method, path, body string
	}{
		{http.MethodPut, "/v1/packs/team/api/1.0.0/yank", `{"reason":"` + strings.Repeat("x", 201) + `"}`},
		{http.MethodPut, "/v1/packs/team/api/1.0.0/yank", `{"reason":"two\nlines"}`},
		{http.MethodPut, "/v1/packs/team/api/1.0.0/yank", `{"reasn":"typo"}`},
		{http.MethodPut, "/v1/packs/team/api/1.0.0/yank", `not json`},
		{http.MethodDelete, "/v1/packs/team/api/1.0.0", `{}`},
		{http.MethodPut, "/v1/packs/team/api/_deprecation", `{"message":"` + strings.Repeat("x", 1025) + `"}`},
	} {
		resp, data := s.do(c.method, c.path, strings.NewReader(c.body), auth(adminToken))
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s %s %s: %d %s, want 400", c.method, c.path, c.body, resp.StatusCode, data)
		}
	}
}

func TestRemoveLeavesATombstone(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	var logs syncBuffer
	s := newServerLogging(t, withAdmin, &logs)
	s.publish("team/api:1.0.0", "v1")
	s.publish("team/api:1.1.0", "v2")
	ctx := context.Background()
	before := metricValue(gatherMetrics(t, s.srv), "mockly_registry_stored_bytes")

	if _, err := s.client(adminToken).RemoveVersion(ctx, s.ref("team/api:1.1.0"), "leaked a key"); err != nil {
		t.Fatal(err)
	}
	ix := s.index("team/api")
	if v := ix.Find("1.1.0"); v == nil || !v.Removed || !v.Yanked || v.YankedReason != "leaked a key" || ix.Latest != "1.0.0" {
		t.Fatalf("tombstone: %+v (latest %q)", v, ix.Latest)
	}
	if _, err := os.Stat(filepath.Join(s.storage, "v1", "packs", "team", "api", "1.1.0")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the removed version's directory is still there (%v)", err)
	}
	for _, f := range []string{"pack.tar.gz", "manifest.json", "info.json"} {
		resp, body := s.get("/v1/packs/team/api/1.1.0/"+f, "")
		if resp.StatusCode != http.StatusGone || !strings.Contains(errorBody(t, resp, body), "leaked a key") {
			t.Errorf("%s of a removed version: %d %s", f, resp.StatusCode, body)
		}
	}
	if after := metricValue(gatherMetrics(t, s.srv), "mockly_registry_stored_bytes"); after >= before {
		t.Errorf("stored bytes %v → %v after a removal", before, after)
	}
	// The tag can never be published again — not even with the same bytes.
	ref := s.ref("team/api:1.1.0")
	_, _, err := s.client(adminToken).Publish(ctx, ref, buildPack(t, ref, "v3", "d"))
	if err == nil || !strings.Contains(err.Error(), "can never be published again") {
		t.Errorf("republishing a removed tag: %v", err)
	}
	// Unyanking a removed version is refused; removing again is a no-op.
	if _, err := s.client(adminToken).Unyank(ctx, ref); err == nil || !strings.Contains(err.Error(), "can't be unyanked") {
		t.Errorf("unyank of a removed version: %v", err)
	}
	if res, err := s.client(adminToken).RemoveVersion(ctx, ref, "again"); err != nil || res.Changed {
		t.Errorf("remove again: %+v %v", res, err)
	}
	// An install that needs it fails with the reason.
	_, _, err = install(t, ref, "")
	if !errors.Is(err, pack.ErrVersionRemoved) || !strings.Contains(err.Error(), "leaked a key") {
		t.Errorf("installing a removed version: %v", err)
	}

	// A restart reconciles without reporting the tombstone as missing.
	s.srv.Close()
	var logs2 syncBuffer
	log, _ := registry.NewLogger(registry.Config{}, &logs2)
	srv, err := registry.New(registry.Config{Storage: s.storage}, log)
	if err != nil {
		t.Fatal(err)
	}
	srv.Close()
	if strings.Contains(logs2.String(), "missing") {
		t.Errorf("the restart reported the removed version:\n%s", logs2.String())
	}
}

// TestYanksSurviveIndexLoss: the record is outside the served tree, and a
// reconcile rebuilds the index's flags (and the tombstone) from it.
func TestYanksSurviveIndexLoss(t *testing.T) {
	s := newServer(t, withAdmin)
	s.publish("team/api:1.0.0", "v1")
	s.publish("team/api:1.1.0", "v2")
	s.publish("team/api:1.2.0", "v3")
	ctx := context.Background()
	c := s.client(adminToken)
	if _, err := c.Yank(ctx, s.ref("team/api:1.2.0"), "slow"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RemoveVersion(ctx, s.ref("team/api:1.0.0"), "gone"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Deprecate(ctx, s.ref("team/api"), "use team/api2"); err != nil {
		t.Fatal(err)
	}
	s.srv.Close()
	if err := os.Remove(filepath.Join(s.storage, "v1", "packs", "team", "api", "index.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.storage, "_state", "v1", "packs", "team", "api", "yanks.json")); err != nil {
		t.Fatalf("no state file: %v", err)
	}
	s2 := newServer(t, func(cfg *registry.Config) { cfg.Storage = s.storage })
	ix := s2.index("team/api")
	if v := ix.Find("1.2.0"); v == nil || !v.Yanked || v.YankedReason != "slow" {
		t.Errorf("yank lost with the index: %+v", v)
	}
	if v := ix.Find("1.0.0"); v == nil || !v.Removed {
		t.Errorf("tombstone lost with the index: %+v", v)
	}
	if ix.Latest != "1.1.0" || ix.Deprecated == nil || ix.Deprecated.Message != "use team/api2" {
		t.Errorf("index after rebuild: latest %q deprecated %+v", ix.Latest, ix.Deprecated)
	}
}

func TestDeprecation(t *testing.T) {
	s := newServer(t, nil)
	s.publish("team/api:1.0.0", "v1")
	ctx := context.Background()
	c := s.client(teamToken)
	if res, err := c.Deprecate(ctx, s.ref("team/api"), "use team/api2"); err != nil || !res.Changed {
		t.Fatalf("deprecate: %+v %v", res, err)
	}
	if ix := s.index("team/api"); ix.Deprecated == nil || ix.Deprecated.Message != "use team/api2" || ix.Deprecated.At.IsZero() {
		t.Errorf("index: %+v", ix.Deprecated)
	}
	if _, body := s.get("/v1/search?q=api", ""); !strings.Contains(string(body), `"deprecated":"use team/api2"`) {
		t.Errorf("search: %s", body)
	}
	if res, err := c.Undeprecate(ctx, s.ref("team/api")); err != nil || !res.Changed {
		t.Fatalf("undeprecate: %+v %v", res, err)
	}
	if ix := s.index("team/api"); ix.Deprecated != nil {
		t.Errorf("still deprecated: %+v", ix.Deprecated)
	}
}

// TestOldIndexShapeUnchanged: a pack nobody yanked, removed or deprecated
// serves an index without any of the new keys — the bytes an old client
// (and an old registry) always had.
func TestOldIndexShapeUnchanged(t *testing.T) {
	s := newServer(t, nil)
	s.publish("team/api:1.0.0", "v1")
	_, body := s.get("/v1/packs/team/api/index.json", "")
	for _, key := range []string{"yanked", "removed", "deprecated"} {
		if strings.Contains(string(body), key) {
			t.Errorf("index of an untouched pack has %q:\n%s", key, body)
		}
	}
	if _, err := os.Stat(filepath.Join(s.storage, "_state")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a state directory exists although nothing was yanked (%v)", err)
	}
}

func TestMirrorFollowsUpstreamYanksAndRemovals(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	up := newServer(t, withAdmin)
	up.publish("team/api:1.0.0", "v1")
	up.publish("team/api:1.1.0", "v2")
	mirror := mirrorOf(t, up.ts.URL, nil)
	ctx := context.Background()

	// Pull 1.0.0 through the mirror.
	if _, _, err := install(t, mirror.ref("team/api:1.0.0"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := up.client(adminToken).Yank(ctx, up.ref("team/api:1.1.0"), "bad"); err != nil {
		t.Fatal(err)
	}
	if _, err := up.client(adminToken).RemoveVersion(ctx, up.ref("team/api:1.0.0"), "leak"); err != nil {
		t.Fatal(err)
	}
	if _, err := up.client(adminToken).Deprecate(ctx, up.ref("team/api"), "moved"); err != nil {
		t.Fatal(err)
	}
	ix := mirror.index("team/api")
	if v := ix.Find("1.1.0"); v == nil || !v.Yanked || v.YankedReason != "bad" {
		t.Errorf("mirror's index doesn't carry the upstream's yank: %+v", v)
	}
	if v := ix.Find("1.0.0"); v == nil || !v.Removed {
		t.Errorf("mirror's index doesn't carry the upstream's removal: %+v", v)
	}
	if ix.Deprecated == nil || ix.Deprecated.Message != "moved" {
		t.Errorf("mirror's index doesn't carry the deprecation: %+v", ix.Deprecated)
	}
	// The pulled copy is purged.
	resp, body := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", "")
	if resp.StatusCode != http.StatusGone || !strings.Contains(string(body), "leak") {
		t.Errorf("removed version on the mirror: %d %s", resp.StatusCode, body)
	}
	if _, err := os.Stat(filepath.Join(mirror.storage, "v1", "packs", "team", "api", "1.0.0")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the mirror kept its copy of a removed version (%v)", err)
	}
	// Yanking an upstream pack on the mirror is refused.
	resp, body = mirror.do(http.MethodPut, "/v1/packs/team/api/1.1.0/yank", strings.NewReader(`{}`), auth(adminToken))
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("yank on the mirror: %d %s", resp.StatusCode, body)
	}
}

func TestMirrorHonorRemovalsOff(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	up := newServer(t, withAdmin)
	up.publish("team/api:1.0.0", "v1")
	up.publish("team/api:1.1.0", "v2")
	off := false
	mirror := mirrorOf(t, up.ts.URL, func(c *registry.Config) { c.Upstream.HonorRemovals = &off })
	if _, _, err := install(t, mirror.ref("team/api:1.0.0"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := up.client(adminToken).RemoveVersion(context.Background(), up.ref("team/api:1.0.0"), "leak"); err != nil {
		t.Fatal(err)
	}
	ix := mirror.index("team/api")
	if v := ix.Find("1.0.0"); v == nil || v.Removed || !v.Yanked {
		t.Errorf("with honor_removals off the pulled copy should be listed as yanked: %+v", v)
	}
	resp, _ := mirror.get("/v1/packs/team/api/1.0.0/pack.tar.gz", "")
	if resp.StatusCode != http.StatusOK {
		t.Errorf("with honor_removals off the pulled copy should be served: %d", resp.StatusCode)
	}
}

// captureWarnings collects pack.Warning for the rest of the test.
func captureWarnings(t *testing.T) *syncBuffer {
	t.Helper()
	var b syncBuffer
	prev := pack.Warning
	pack.Warning = func(msg string) { _, _ = b.Write([]byte(msg + "\n")) }
	t.Cleanup(func() { pack.Warning = prev })
	return &b
}

func TestInstallAndYankedVersions(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	s := newServer(t, withAdmin)
	s.publish("team/api:1.0.0", "v1")
	s.publish("team/api:1.1.0", "v2")
	ctx := context.Background()
	in := &pack.Installer{Client: s.client("")}
	t.Cleanup(func() { in.Close() }) //nolint:errcheck
	run := func(tag string, lock *pack.LockFile, opts pack.InstallOptions) (*pack.LockFile, error) {
		t.Helper()
		_, l, err := in.Install(ctx, []pack.Spec{{Ref: s.ref("team/api:" + tag)}}, lock, opts)
		return l, err
	}
	lock, err := run("^1.0.0", nil, pack.InstallOptions{})
	if err != nil || lock.Find(s.ref("team/api").RepositoryRef()).ResolvedTag != "1.1.0" {
		t.Fatalf("first install: %v %+v", err, lock)
	}
	if _, err := s.client(adminToken).Yank(ctx, s.ref("team/api:1.1.0"), "bad refunds"); err != nil {
		t.Fatal(err)
	}
	warnings := captureWarnings(t)
	key := s.ref("team/api").RepositoryRef()

	// Locked and cached: no request at all, so nothing is known or said.
	if _, err := run("^1.0.0", lock, pack.InstallOptions{Mode: pack.ModeFrozen}); err != nil {
		t.Fatalf("frozen, warm cache: %v", err)
	}
	if warnings.String() != "" {
		t.Errorf("a warm-cache install warned (it must not use the network): %s", warnings.String())
	}
	// --deny-yanked asks the index, and refuses.
	var yanked *pack.YankedError
	if _, err := run("^1.0.0", lock, pack.InstallOptions{Mode: pack.ModeFrozen, DenyYanked: true}); !errors.As(err, &yanked) {
		t.Errorf("--deny-yanked with a yanked lock entry: %v", err)
	}

	// Cold cache: the network is used anyway, so the yank is reported — and
	// frozen does not fail on it.
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	if _, err := run("^1.0.0", lock, pack.InstallOptions{Mode: pack.ModeFrozen}); err != nil {
		t.Fatalf("frozen, cold cache: %v", err)
	}
	if w := warnings.String(); !strings.Contains(w, "1.1.0 is pinned in mockly.lock but was yanked: bad refunds") {
		t.Errorf("no warning about the yanked lock entry: %q", w)
	}

	// A fresh range resolve skips it; an exact pin gets it, with a warning.
	fresh, err := run("^1.0.0", nil, pack.InstallOptions{})
	if err != nil || fresh.Find(key).ResolvedTag != "1.0.0" {
		t.Errorf("range resolve with 1.1.0 yanked: %v %+v", err, fresh)
	}
	exact, err := run("1.1.0", nil, pack.InstallOptions{})
	if err != nil || exact.Find(key).ResolvedTag != "1.1.0" || !strings.Contains(warnings.String(), "1.1.0 is yanked: bad refunds") {
		t.Errorf("exact pin of a yanked version: %v %+v %q", err, exact, warnings.String())
	}
	// update moves off it.
	moved, err := run("^1.0.0", lock, pack.InstallOptions{Mode: pack.ModeUpdate})
	if err != nil || moved.Find(key).ResolvedTag != "1.0.0" {
		t.Errorf("update with the locked version yanked: %v %+v", err, moved)
	}

	// Deprecation is said on every resolve that reads the index.
	if _, err := s.client(adminToken).Deprecate(ctx, s.ref("team/api"), "use team/api2"); err != nil {
		t.Fatal(err)
	}
	if _, err := run("^1.0.0", nil, pack.InstallOptions{}); err != nil || !strings.Contains(warnings.String(), "is deprecated: use team/api2") {
		t.Errorf("no deprecation warning: %v %q", err, warnings.String())
	}

	// Removed: a cold-cache frozen install of the lock fails with the reason.
	relock, err := run("^1.0.0", nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.client(adminToken).RemoveVersion(ctx, s.ref("team/api:1.0.0"), "leaked a key"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	_, err = run("^1.0.0", relock, pack.InstallOptions{Mode: pack.ModeFrozen})
	if !errors.Is(err, pack.ErrVersionRemoved) || !strings.Contains(err.Error(), "leaked a key") {
		t.Errorf("frozen install of a removed lock entry: %v", err)
	}
}
