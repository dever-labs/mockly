package registry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

	mirror := newServer(t, func(c *registry.Config) { c.Upstream = &registry.UpstreamConfig{URL: up.ts.URL} })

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
	mirror := newServer(t, func(c *registry.Config) { c.Upstream = &registry.UpstreamConfig{URL: up.ts.URL} })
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

	mirror := newServer(t, func(c *registry.Config) { c.Upstream = &registry.UpstreamConfig{URL: tamper.URL} })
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
