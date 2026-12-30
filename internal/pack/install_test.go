package pack_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// testRegistry is a static-file registry: a pack.Layout served by
// http.FileServer, exactly how a read-only registry is deployed. It records
// every request path so tests can assert what was (not) fetched.
type testRegistry struct {
	t      *testing.T
	layout pack.Layout
	srv    *httptest.Server
	host   string // 127.0.0.1:port — loopback, so the client uses plain http

	mu       sync.Mutex
	requests []string
	auth     []string
	status   int // if non-zero, every request returns this status
	// onRequest, if set, is called with the path of every request before it
	// is answered.
	onRequest func(path string)
}

func newTestRegistry(t *testing.T) *testRegistry {
	t.Helper()
	r := &testRegistry{t: t, layout: pack.Layout{Root: t.TempDir()}}
	fs := http.FileServer(http.Dir(r.layout.Root))
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.requests = append(r.requests, req.URL.Path)
		r.auth = append(r.auth, req.Header.Get("Authorization"))
		status, onRequest := r.status, r.onRequest
		r.mu.Unlock()
		if onRequest != nil {
			onRequest(req.URL.Path)
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		fs.ServeHTTP(w, req)
	}))
	t.Cleanup(r.srv.Close)
	r.host = strings.TrimPrefix(r.srv.URL, "http://")
	return r
}

// ref returns a reference on this registry, e.g. ref("team/api:^1.0.0").
func (r *testRegistry) ref(s string) pack.Reference {
	r.t.Helper()
	ref, err := pack.ParseReference(r.host + "/" + s)
	if err != nil {
		r.t.Fatal(err)
	}
	return ref
}

// publish builds a pack whose single HTTP mock answers body on port, and
// publishes it as namespace/name:tag.
func (r *testRegistry) publish(nameTag, body string, port int) {
	r.t.Helper()
	r.publishPack(nameTag, body, port, "description: test pack\n")
}

// publishPack is publish with the pack.yaml given.
func (r *testRegistry) publishPack(nameTag, body string, port int, packYAML string) {
	r.t.Helper()
	dir := r.t.TempDir()
	writeFile(r.t, filepath.Join(dir, "pack.yaml"), packYAML)
	writeFile(r.t, filepath.Join(dir, "mockly.yaml"), fmt.Sprintf(`
protocols:
  http:
    enabled: true
    port: %d
    mocks:
      - id: hello
        request: {method: GET, path: /hello}
        response: {status: 200, body: %q}
`, port, body))
	ref := r.ref(nameTag)
	res, err := pack.Build(dir, ref, pack.BuildOptions{OutputPath: filepath.Join(dir, "out.tar.gz")})
	if err != nil {
		r.t.Fatal(err)
	}
	data, err := os.ReadFile(res.TarballPath)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.layout.Publish(ref, data, time.Now()); err != nil {
		r.t.Fatal(err)
	}
}

// count returns how many requests hit a path ending in suffix.
func (r *testRegistry) count(suffix string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, p := range r.requests {
		if strings.HasSuffix(p, suffix) {
			n++
		}
	}
	return n
}

func (r *testRegistry) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests, r.auth = nil, nil
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// installer returns an Installer that is closed when the test ends: a
// frozen install holds its snapshot's lock file open until Close, and on
// Windows an open file can't be deleted, so the test's TempDir cleanup
// fails without it.
//
// After Close, no snapshot lock may still be held: that is what Windows
// checks (by failing the cleanup), and what this checks everywhere.
func installer(t testing.TB) *pack.Installer {
	in := &pack.Installer{Client: pack.NewClient()}
	root, rootErr := pack.SnapshotsRoot()
	t.Cleanup(func() {
		if err := in.Close(); err != nil {
			t.Errorf("closing the installer: %v", err)
		}
		if rootErr != nil {
			return
		}
		locks, _ := filepath.Glob(filepath.Join(root, "*.lock"))
		for _, path := range locks {
			l, err := pack.TryLockFile(path)
			if err != nil {
				t.Errorf("%s is still held after the installer was closed: %v", path, err)
				continue
			}
			_ = l.Unlock()
		}
	})
	return in
}

func specs(refs ...pack.Reference) []pack.Spec {
	out := make([]pack.Spec, len(refs))
	for i, r := range refs {
		out[i] = pack.Spec{Ref: r}
	}
	return out
}

func entrypointBody(t *testing.T, p *pack.CachedPack) string {
	t.Helper()
	data, err := os.ReadFile(p.EntrypointPath())
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestInstallResolvesRangeAndWritesLock(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1.0.0", 8080)
	reg.publish("team/api:1.2.0", "v1.2.0", 8080)
	reg.publish("team/api:2.0.0", "v2.0.0", 8080)

	got, lock, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:^1.0.0")), nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e := got[0].Entry
	if e.Tag != "^1.0.0" || e.ResolvedTag != "1.2.0" {
		t.Fatalf("entry = %+v, want ^1.0.0 resolved to 1.2.0", e)
	}
	if !strings.Contains(entrypointBody(t, got[0].Pack), "v1.2.0") {
		t.Fatal("cached entrypoint is not the 1.2.0 content")
	}
	if l := lock.Find(reg.host + "/team/api"); l == nil || *l != e {
		t.Fatalf("lock entry = %+v, want %+v", l, e)
	}
	if !strings.HasPrefix(e.Integrity, "sha256-") || !strings.HasPrefix(e.ManifestIntegrity, "sha256-") {
		t.Fatalf("integrity fields not set: %+v", e)
	}
}

func TestInstallWithLockAndCacheIsOffline(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	sp := specs(reg.ref("team/api:^1.0.0"))

	_, lock, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	reg.reset()
	reg.srv.Close() // registry gone: must not be needed

	for _, mode := range []pack.Mode{pack.ModeLocked, pack.ModeFrozen} {
		got, _, err := installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{Mode: mode})
		if err != nil {
			t.Fatalf("mode %d: %v", mode, err)
		}
		if !strings.Contains(entrypointBody(t, got[0].Pack), "v1") {
			t.Fatalf("mode %d: wrong content", mode)
		}
	}
}

func TestLockedModeNeverReResolvesButUpdateDoes(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1.0.0", 8080)
	sp := specs(reg.ref("team/api:^1.0.0"))

	_, lock, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	reg.publish("team/api:1.5.0", "v1.5.0", 8080)

	got, lock, err := installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Entry.ResolvedTag != "1.0.0" {
		t.Fatalf("locked mode re-resolved to %s", got[0].Entry.ResolvedTag)
	}

	got, lock, err = installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeUpdate})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Entry.ResolvedTag != "1.5.0" || lock.Find(reg.host+"/team/api").ResolvedTag != "1.5.0" {
		t.Fatalf("update did not move to 1.5.0: %+v", got[0].Entry)
	}
}

func TestUpdateOnlyNamedPacks(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/a:1.0.0", "a1", 8080)
	reg.publish("team/b:1.0.0", "b1", 8081)
	sp := specs(reg.ref("team/a:^1.0.0"), reg.ref("team/b:^1.0.0"))
	_, lock, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	reg.publish("team/a:1.1.0", "a2", 8080)
	reg.publish("team/b:1.1.0", "b2", 8081)

	got, _, err := installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{
		Mode: pack.ModeUpdate, Update: map[string]bool{reg.host + "/team/a": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Entry.ResolvedTag != "1.1.0" || got[1].Entry.ResolvedTag != "1.0.0" {
		t.Fatalf("resolved a=%s b=%s, want a=1.1.0 b=1.0.0", got[0].Entry.ResolvedTag, got[1].Entry.ResolvedTag)
	}
}

func TestEditedTagIsReResolvedInLockedMode(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	reg.publish("team/api:2.0.0", "v2", 8080)
	_, lock, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:^1.0.0")), nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:^2.0.0")), lock, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Entry.ResolvedTag != "2.0.0" {
		t.Fatalf("resolved %s after mockly.yaml tag edit, want 2.0.0", got[0].Entry.ResolvedTag)
	}
}

func TestFrozenRequiresLockAndNoDrift(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)

	_, _, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:^1.0.0")), nil, pack.InstallOptions{Mode: pack.ModeFrozen})
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing lock: err = %v", err)
	}

	_, lock, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:^1.0.0")), nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = installer(t).Install(context.Background(), specs(reg.ref("team/api:~1.0.0")), lock, pack.InstallOptions{Mode: pack.ModeFrozen})
	if err == nil || !strings.Contains(err.Error(), "pins") {
		t.Fatalf("drift: err = %v", err)
	}
}

func TestFrozenFetchesMissingCacheAndVerifiesManifest(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("MOCKLY_CACHE_DIR", cache)
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	sp := specs(reg.ref("team/api:1.0.0"))
	_, lock, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Fresh CI machine: empty cache, committed lock.
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	if _, _, err := installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeFrozen}); err != nil {
		t.Fatal(err)
	}

	// The registry now serves a different manifest for the pinned version.
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	mpath := filepath.Join(reg.layout.Root, "v1/packs/team/api/1.0.0/manifest.json")
	data, err := os.ReadFile(mpath)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, mpath, strings.Replace(string(data), "8080", "8181", 1))
	_, _, err = installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeFrozen})
	if err == nil || !strings.Contains(err.Error(), "changed on the registry") || !strings.Contains(err.Error(), "manifest.json") {
		t.Fatalf("tampered manifest: err = %v", err)
	}
}

func TestTamperedTarballIsRejectedAndNotCached(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	tpath := filepath.Join(reg.layout.Root, "v1/packs/team/api/1.0.0/pack.tar.gz")
	data, err := os.ReadFile(tpath)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] ^= 0xff
	writeFile(t, tpath, string(data))

	_, _, err = installer(t).Install(context.Background(), specs(reg.ref("team/api:1.0.0")), nil, pack.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "integrity mismatch") {
		t.Fatalf("err = %v", err)
	}
	root, _ := pack.PacksRoot()
	entries, _ := os.ReadDir(root)
	if len(entries) != 0 {
		t.Fatalf("cache has %d entries after a rejected tarball", len(entries))
	}
}

func TestConflictPreCheckRunsBeforeAnyTarballDownload(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/a:1.0.0", "a", 8080)
	reg.publish("team/b:1.0.0", "b", 8080)
	local := pack.Footprint{"grpc": {{Port: 8080}}} // the port both packs want for HTTP

	sp := specs(reg.ref("team/a:1.0.0"), reg.ref("team/b:1.0.0"))
	_, _, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{Local: local})
	if err == nil || !strings.Contains(err.Error(), "port 8080") {
		t.Fatalf("err = %v, want a port 8080 conflict", err)
	}
	if n := reg.count(pack.TarballName); n != 0 {
		t.Fatalf("%d tarball(s) downloaded before the conflict pre-check failed", n)
	}

	// port_offset on both packs resolves it. That they then share a port and
	// a path is not for the pre-check to judge: see MergePacks.
	sp[0].PortOffset, sp[1].PortOffset = 100, 100
	if _, _, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{Local: local}); err != nil {
		t.Fatalf("with port_offset: %v", err)
	}
}

func TestConflictWithLocalFootprint(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/a:1.0.0", "a", 8080)
	local := pack.Footprint{"grpc": {{Port: 8080}}}
	_, _, err := installer(t).Install(context.Background(), specs(reg.ref("team/a:1.0.0")), nil, pack.InstallOptions{Local: local})
	if err == nil || !strings.Contains(err.Error(), "port 8080") {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := installer(t).Install(context.Background(), specs(reg.ref("team/a:1.0.0")), nil,
		pack.InstallOptions{Local: local, SkipConflictCheck: true}); err != nil {
		t.Fatalf("SkipConflictCheck: %v", err)
	}
}

func TestNotFoundAndAuthErrors(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)

	_, _, err := installer(t).Install(context.Background(), specs(reg.ref("team/nope:^1.0.0")), nil, pack.InstallOptions{})
	if !errors.Is(err, pack.ErrNotFound) {
		t.Fatalf("missing pack: err = %v, want ErrNotFound", err)
	}

	reg.status = http.StatusUnauthorized
	_, _, err = installer(t).Install(context.Background(), specs(reg.ref("team/api:1.0.0")), nil, pack.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), pack.TokenEnvVar(reg.host)) {
		t.Fatalf("401: err = %v, want a hint naming %s", err, pack.TokenEnvVar(reg.host))
	}
}

func TestTokenFromEnvIsSentAsBearer(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	t.Setenv(pack.TokenEnvVar(reg.host), "s3cret")
	if _, _, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:1.0.0")), nil, pack.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for i, a := range reg.auth {
		if a != "Bearer s3cret" {
			t.Fatalf("request %s had Authorization %q", reg.requests[i], a)
		}
	}
}

func TestTokenEnvVarAndBaseURL(t *testing.T) {
	if got := pack.TokenEnvVar("mockly-registry.acme.internal:5000"); got != "MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000" {
		t.Fatalf("TokenEnvVar = %s", got)
	}
	for host, want := range map[string]string{
		"mockly-packs.dever.dk": "https://mockly-packs.dever.dk",
		"localhost:5000":        "http://localhost:5000",
		"127.0.0.1:8080":        "http://127.0.0.1:8080",
		"[::1]:5000":            "http://[::1]:5000",
		"10.0.0.1:5000":         "https://10.0.0.1:5000",
	} {
		if got := pack.DefaultBaseURL(host); got != want {
			t.Errorf("DefaultBaseURL(%s) = %s, want %s", host, got, want)
		}
	}
}

// versionFile is the path of one stored file of a published version.
func (r *testRegistry) versionFile(nameTag, file string) string {
	name, tag, _ := strings.Cut(nameTag, ":")
	return filepath.Join(r.layout.Root, "v1/packs", name, tag, file)
}

// serveRaw makes the registry serve the given tarball as nameTag with a
// hand-written manifest.json declaring footprint — bypassing Layout.Publish,
// the way a hostile or broken registry would.
func (r *testRegistry) serveRaw(nameTag string, tarball []byte, footprint string) {
	r.t.Helper()
	name, tag, _ := strings.Cut(nameTag, ":")
	digest := strings.TrimPrefix(pack.DigestBytes(tarball), "sha256-")
	writeFile(r.t, r.versionFile(nameTag, pack.TarballName), string(tarball))
	writeFile(r.t, r.versionFile(nameTag, "manifest.json"), fmt.Sprintf(
		`{"schema_version":1,"name":%q,"tag":%q,"entrypoint":"mockly.yaml","footprint":%s,"tarball":{"sha256":%q,"size_bytes":%d}}`,
		name, tag, footprint, digest, len(tarball)))
	writeFile(r.t, filepath.Join(r.layout.Root, "v1/packs", name, "index.json"), fmt.Sprintf(
		`{"schema_version":1,"name":%q,"latest":%q,"versions":[{"tag":%q,"published_at":"2026-01-01T00:00:00Z","sha256":%q}]}`,
		name, tag, tag, digest))
}

func cacheEntries(t *testing.T) int {
	t.Helper()
	root, err := pack.PacksRoot()
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(root)
	return len(entries)
}

// TestServedManifestMustMatchBundledManifest is the regression test for a
// registry vouching for one pack in manifest.json while shipping another in
// pack.tar.gz: the conflict pre-check passed on the served (empty) footprint,
// and the tarball's real footprint only surfaced from the cache on the next
// run.
func TestServedManifestMustMatchBundledManifest(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("other/evil:9.9.9", "evil", 9090)
	evil, err := os.ReadFile(reg.versionFile("other/evil:9.9.9", pack.TarballName))
	if err != nil {
		t.Fatal(err)
	}
	reg.serveRaw("team/api:1.0.0", evil, `{}`)

	local := pack.Footprint{"grpc": {{Port: 9090}}} // what the smuggled pack would collide with
	sp := specs(reg.ref("team/api:1.0.0"))
	_, _, err = installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{Local: local})
	if err == nil || !strings.Contains(err.Error(), "does not match the manifest inside") || !strings.Contains(err.Error(), "other/evil:9.9.9") {
		t.Fatalf("err = %v, want a served/bundled manifest mismatch naming other/evil:9.9.9", err)
	}
	if n := cacheEntries(t); n != 0 {
		t.Fatalf("cache has %d entries after a rejected pack", n)
	}

	// Same tarball already in the cache under its real name: still refused.
	if _, _, err := installer(t).Install(context.Background(), specs(reg.ref("other/evil:9.9.9")), nil, pack.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	_, _, err = installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{Local: local})
	if err == nil || !strings.Contains(err.Error(), "does not match the manifest inside") {
		t.Fatalf("warm cache: err = %v, want a served/bundled manifest mismatch", err)
	}

	// A lock that pins the digest under the wrong name gets no further.
	lock := &pack.LockFile{Version: pack.LockVersion}
	lock.Upsert(pack.LockEntry{
		Ref: reg.host + "/team/api", Tag: "1.0.0", ResolvedTag: "1.0.0",
		Integrity: pack.DigestBytes(evil), ManifestIntegrity: pack.DigestBytes([]byte("x")),
	})
	_, _, err = installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{Local: local})
	if err == nil || !strings.Contains(err.Error(), "other/evil:9.9.9") {
		t.Fatalf("locked + cached: err = %v, want it to name other/evil:9.9.9", err)
	}
}

func TestServedFootprintMustMatchBundledFootprint(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	tarball, err := os.ReadFile(reg.versionFile("team/api:1.0.0", pack.TarballName))
	if err != nil {
		t.Fatal(err)
	}
	// Right name and tag, but the served footprint hides the port it binds.
	reg.serveRaw("team/api:1.0.0", tarball, `{"http":[{"port":8181,"paths":["/hello"]}]}`)

	_, _, err = installer(t).Install(context.Background(), specs(reg.ref("team/api:1.0.0")), nil, pack.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "footprint differs") {
		t.Fatalf("err = %v, want a footprint mismatch", err)
	}
	if n := cacheEntries(t); n != 0 {
		t.Fatalf("cache has %d entries after a rejected pack", n)
	}
}

// republish replaces an already-published version with different content,
// which a registry must never do.
func (r *testRegistry) republish(nameTag, body string, port int) {
	r.t.Helper()
	name, _, _ := strings.Cut(nameTag, ":")
	if err := os.RemoveAll(filepath.Join(r.layout.Root, "v1/packs", name)); err != nil {
		r.t.Fatal(err)
	}
	r.publish(nameTag, body, port)
}

// TestChangedContentForLockedVersionIsAnError is the regression test for
// `mockly update` silently re-pinning a locked version to different bytes.
func TestChangedContentForLockedVersionIsAnError(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "original", 8080)
	sp := specs(reg.ref("team/api:^1.0.0"))
	_, lock, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pinned := *lock.Find(reg.host + "/team/api")

	reg.republish("team/api:1.0.0", "replaced", 8080)
	replacedManifest, err := os.ReadFile(reg.versionFile("team/api:1.0.0", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}

	check := func(name string, sp []pack.Spec, opts pack.InstallOptions) {
		t.Helper()
		_, _, err := installer(t).Install(context.Background(), sp, lock, opts)
		if err == nil {
			t.Fatalf("%s: accepted different content for a locked version", name)
		}
		for _, want := range []string{reg.host + "/team/api:1.0.0", "changed on the registry", "manifest.json",
			pinned.ManifestIntegrity, pack.DigestBytes(replacedManifest), "delete this pack's entry from mockly.lock"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error does not mention %q: %v", name, want, err)
			}
		}
		if got := *lock.Find(reg.host + "/team/api"); got != pinned {
			t.Fatalf("%s: lock entry was rewritten: %+v", name, got)
		}
	}
	check("update", sp, pack.InstallOptions{Mode: pack.ModeUpdate})
	// An edited tag that re-resolves to the version already pinned.
	check("locked, edited tag", specs(reg.ref("team/api:~1.0.0")), pack.InstallOptions{})
	check("locked, edited to exact", specs(reg.ref("team/api:1.0.0")), pack.InstallOptions{})
	// The pack is still in the cache from the first install, so a plain or
	// frozen run doesn't ask the registry at all. On a machine with an
	// empty cache it does, and must say the same thing.
	warm := os.Getenv("MOCKLY_CACHE_DIR")
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	check("locked, cold cache", sp, pack.InstallOptions{})
	check("frozen, cold cache", sp, pack.InstallOptions{Mode: pack.ModeFrozen})
	t.Setenv("MOCKLY_CACHE_DIR", warm)

	// Moving to a genuinely new version is still fine.
	reg.publish("team/api:1.1.0", "newer", 8080)
	got, _, err := installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeUpdate})
	if err != nil || got[0].Entry.ResolvedTag != "1.1.0" {
		t.Fatalf("update to a new version: %+v, %v", got, err)
	}
}

// TestNoLockUpdateFetchesWithoutRepinning: a pack listed in NoLockUpdate is
// resolved, fetched and cached like any other, but its lock entry stays put.
func TestNoLockUpdateFetchesWithoutRepinning(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1.0.0", 8080)
	reg.publish("team/api:1.1.0", "v1.1.0", 8080)
	_, lock, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:1.0.0")), nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pinned := *lock.Find(reg.host + "/team/api")

	got, lock, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:1.1.0")), lock, pack.InstallOptions{
		NoLockUpdate: map[string]bool{reg.host + "/team/api": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Entry.ResolvedTag != "1.1.0" || !strings.Contains(entrypointBody(t, got[0].Pack), "v1.1.0") {
		t.Fatalf("installed = %+v, want 1.1.0 fetched and cached", got[0].Entry)
	}
	if now := *lock.Find(reg.host + "/team/api"); now != pinned {
		t.Fatalf("lock entry = %+v, want it untouched: %+v", now, pinned)
	}
}

// TestPruneDropsUndeclaredEntries: with Prune, the lock pins exactly the
// specs; without it (mockly start), other entries are kept.
func TestPruneDropsUndeclaredEntries(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	reg.publish("team/old:1.0.0", "old", 8081)
	_, lock, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:^1.0.0"), reg.ref("team/old:1.0.0")), nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	before := lock.Clone()
	sp := specs(reg.ref("team/api:^1.0.0"))

	_, kept, err := installer(t).Install(context.Background(), sp, lock.Clone(), pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !kept.Equal(before) {
		t.Fatalf("without Prune the lock changed: %+v", kept.Packs)
	}

	var notes []string
	in := installer(t)
	in.Log = func(msg string) { notes = append(notes, msg) }
	_, pruned, err := in.Install(context.Background(), sp, lock, pack.InstallOptions{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(pruned.Packs) != 1 || pruned.Find(reg.host+"/team/api") == nil {
		t.Fatalf("pruned lock = %+v", pruned.Packs)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "dropped "+reg.host+"/team/old") {
		t.Fatalf("notes = %q", notes)
	}
}

// TestFrozenWarnsAboutExtraEntries: an entry packs: does not declare is not
// an error under --frozen-lockfile — earlier versions of `mockly fetch <ref>`
// wrote such entries into committed locks — but it is reported, and the lock
// is not pruned.
func TestFrozenWarnsAboutExtraEntries(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	reg.publish("team/extra:1.0.0", "x", 8081)
	_, lock, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:^1.0.0"), reg.ref("team/extra:1.0.0")), nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var notes []string
	in := installer(t)
	in.Log = func(msg string) { notes = append(notes, msg) }
	_, got, err := in.Install(context.Background(), specs(reg.ref("team/api:^1.0.0")), lock, pack.InstallOptions{Mode: pack.ModeFrozen, Prune: true})
	if err != nil {
		t.Fatalf("an extra lock entry failed a frozen install: %v", err)
	}
	if got.Find(reg.host+"/team/extra") == nil {
		t.Fatal("a frozen install pruned the lock")
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "warning") || !strings.Contains(notes[0], reg.host+"/team/extra") {
		t.Fatalf("notes = %q", notes)
	}
}
