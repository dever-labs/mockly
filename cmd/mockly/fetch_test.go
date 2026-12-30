package main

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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

func TestSavePackRefPreservesCommentsAndAppends(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mockly.yaml")
	orig := `# my mocks
protocols:
  http:
    enabled: true # keep me
    port: 8080
`
	if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := savePackRef(path, "team/api:^1.0.0"); err != nil {
		t.Fatal(err)
	}
	if err := savePackRef(path, "acme.io/team/other:2.0.0"); err != nil {
		t.Fatal(err)
	}
	got := readFile(t, path)
	for _, want := range []string{"# my mocks", "# keep me", "port: 8080", "- ref: team/api:^1.0.0", "- ref: acme.io/team/other:2.0.0"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestSavePackRefReplacesSamePack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mockly.yaml")
	if err := os.WriteFile(path, []byte("packs:\n  - ref: team/api:^1.0.0\n    port_offset: 100\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := savePackRef(path, "team/api:^2.0.0"); err != nil {
		t.Fatal(err)
	}
	got := readFile(t, path)
	if strings.Contains(got, "^1.0.0") || !strings.Contains(got, "^2.0.0") || !strings.Contains(got, "port_offset: 100") {
		t.Fatalf("got:\n%s", got)
	}
	if strings.Count(got, "- ref:") != 1 {
		t.Fatalf("expected one entry, got:\n%s", got)
	}
}

func TestSavePackRefCreatesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mockly.yaml")
	if err := savePackRef(path, "team/api"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "packs:\n  - ref: team/api\n" {
		t.Fatalf("got %q", got)
	}
}

// TestFetchAndUpdateCommands drives the real commands against a static-file
// registry on loopback.
func TestFetchAndUpdateCommands(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	layout := pack.Layout{Root: t.TempDir()}
	srv := httptest.NewServer(http.FileServer(http.Dir(layout.Root)))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	publish := func(tag string) {
		t.Helper()
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "pack.yaml"), "description: d\n")
		writeTestFile(t, filepath.Join(dir, "mockly.yaml"), fmt.Sprintf(
			"protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n      - id: m\n        request: {method: GET, path: /x}\n        response: {status: 200, body: %q}\n", tag))
		ref, err := pack.ParseReference(host + "/team/api:" + tag)
		if err != nil {
			t.Fatal(err)
		}
		res, err := pack.Build(dir, ref, pack.BuildOptions{OutputPath: filepath.Join(dir, "p.tgz")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := layout.Publish(ref, []byte(readFile(t, res.TarballPath)), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	publish("1.0.0")

	proj := t.TempDir()
	cfgPath := filepath.Join(proj, "mockly.yaml")
	writeTestFile(t, cfgPath, "packs:\n  - ref: "+host+"/team/api:^1.0.0\n")
	lockPath := filepath.Join(proj, pack.LockFileName)

	run := func(c func() *cobra.Command, args ...string) {
		t.Helper()
		cfgFile = cfgPath
		cmd := c()
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%s %v: %v", cmd.Use, args, err)
		}
	}
	resolvedTag := func() string {
		t.Helper()
		lock, err := pack.LoadLock(lockPath)
		if err != nil || lock == nil {
			t.Fatalf("lock: %v %v", lock, err)
		}
		return lock.Find(host + "/team/api").ResolvedTag
	}

	run(fetchCmd)
	if got := resolvedTag(); got != "1.0.0" {
		t.Fatalf("after fetch: %s", got)
	}

	publish("1.1.0")
	run(fetchCmd)
	if got := resolvedTag(); got != "1.0.0" {
		t.Fatalf("fetch must not re-resolve a locked pack, got %s", got)
	}

	run(updateCmd)
	if got := resolvedTag(); got != "1.1.0" {
		t.Fatalf("after update: %s", got)
	}

	// Ad-hoc fetch + --save adds a second pack to mockly.yaml.
	run(fetchCmd, host+"/team/api:1.0.0", "--save")
	if got := readFile(t, cfgPath); !strings.Contains(got, host+"/team/api:1.0.0") || strings.Count(got, "- ref:") != 1 {
		t.Fatalf("--save should have replaced the existing entry:\n%s", got)
	}
}

// packFixture is a project directory (mockly.yaml + mockly.lock) next to a
// static-file registry on loopback, for driving the real commands.
type packFixture struct {
	t        *testing.T
	layout   pack.Layout
	host     string
	cfgPath  string
	lockPath string
	requests atomic.Int64 // registry requests served so far
}

func newPackFixture(t *testing.T, config string) *packFixture {
	t.Helper()
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	f := &packFixture{t: t, layout: pack.Layout{Root: t.TempDir()}}
	files := http.FileServer(http.Dir(f.layout.Root))
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		files.ServeHTTP(w, r)
	}))
	// Not on a port handed out to the servers under test (see handedOut).
	srv.Listener.Close() //nolint:errcheck,gosec // replaced
	srv.Listener = listenUnreserved(t)
	srv.Start()
	t.Cleanup(srv.Close)
	f.host = strings.TrimPrefix(srv.URL, "http://")
	proj := t.TempDir()
	f.cfgPath = filepath.Join(proj, "mockly.yaml")
	f.lockPath = filepath.Join(proj, pack.LockFileName)
	writeTestFile(t, f.cfgPath, strings.ReplaceAll(config, "HOST", f.host))
	return f
}

// publish publishes namespace/name:tag as a pack with one HTTP mock for path
// on port 8080. The mock's id is the pack's name ("team/api" -> "team-api"),
// so two packs' mocks are different mocks, not overrides of one another.
func (f *packFixture) publish(nameTag, path string) {
	f.t.Helper()
	name, _, _ := strings.Cut(nameTag, ":")
	f.publishConfig(nameTag, fmt.Sprintf(
		"protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n      - id: %s\n        request: {method: GET, path: %s}\n        response: {status: 200, body: %q}\n",
		strings.ReplaceAll(name, "/", "-"), path, nameTag))
}

// publishConfig publishes namespace/name:tag as a pack whose entrypoint is
// the given mockly.yaml.
func (f *packFixture) publishConfig(nameTag, mocklyYAML string) {
	f.t.Helper()
	dir := f.t.TempDir()
	writeTestFile(f.t, filepath.Join(dir, "pack.yaml"), "description: d\n")
	writeTestFile(f.t, filepath.Join(dir, "mockly.yaml"), mocklyYAML)
	ref, err := pack.ParseReference(f.host + "/" + nameTag)
	if err != nil {
		f.t.Fatal(err)
	}
	res, err := pack.Build(dir, ref, pack.BuildOptions{OutputPath: filepath.Join(dir, "p.tgz")})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.layout.Publish(ref, []byte(readFile(f.t, res.TarballPath)), time.Now()); err != nil {
		f.t.Fatal(err)
	}
}

// publishRaw publishes namespace/name:tag as a hand-made tarball around the
// given mockly.yaml, the way a tool other than `mockly pack` (or an older
// one) could: nothing checks that the pack loads. The manifest's footprint is
// the config's real one unless mutate changes it.
func (f *packFixture) publishRaw(nameTag, mocklyYAML string, mutate func(*pack.Manifest)) {
	f.t.Helper()
	ref, err := pack.ParseReference(f.host + "/" + nameTag)
	if err != nil {
		f.t.Fatal(err)
	}
	src := filepath.Join(f.t.TempDir(), "mockly.yaml")
	writeTestFile(f.t, src, mocklyYAML)
	cfg, err := config.Load(src)
	if err != nil {
		f.t.Fatal(err)
	}
	m := &pack.Manifest{SchemaVersion: pack.SchemaVersion, Name: ref.Repository(), Tag: ref.Tag, Entrypoint: "mockly.yaml", Footprint: pack.ComputeFootprint(cfg)}
	if mutate != nil {
		mutate(m)
	}
	manifest, err := json.Marshal(m)
	if err != nil {
		f.t.Fatal(err)
	}
	info := fmt.Sprintf(`{"schema_version":%d,"name":%q,"tag":%q}`, pack.SchemaVersion, m.Name, m.Tag)
	sum := sha256.Sum256([]byte(mocklyYAML))

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range [][2]string{
		{"manifest.json", string(manifest)}, {"info.json", info}, {"mockly.yaml", mocklyYAML},
		{"CHECKSUMS.sha256", hex.EncodeToString(sum[:]) + "  mockly.yaml\n"},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: e[0], Mode: 0o644, Size: int64(len(e[1])), Typeflag: tar.TypeReg}); err != nil {
			f.t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e[1])); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		f.t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.layout.Publish(ref, buf.Bytes(), time.Now()); err != nil {
		f.t.Fatal(err)
	}
}

// captureOutput runs fn with os.Stdout and os.Stderr redirected, and returns
// what it wrote to each.
func captureOutput(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()
	redirect := func(target **os.File) (restore func() string) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		orig := *target
		*target = w
		out := make(chan string, 1)
		go func() {
			data, _ := io.ReadAll(r)
			out <- string(data)
		}()
		return func() string {
			*target = orig
			w.Close() //nolint:errcheck,gosec // test pipe
			return <-out
		}
	}
	restoreOut, restoreErr := redirect(&os.Stdout), redirect(&os.Stderr)
	// Deferred, so both are put back even if fn ends the test.
	defer func() { stdout, stderr = restoreOut(), restoreErr() }()
	fn()
	return
}

// execCmd executes one command constructor with args, returning its error.
func execCmd(c func() *cobra.Command, args ...string) error {
	cmd := c()
	cmd.SetArgs(args)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	return cmd.Execute()
}

// run executes a command against the fixture's project and returns its error.
func (f *packFixture) run(c func() *cobra.Command, args ...string) error {
	f.t.Helper()
	cfgFile = f.cfgPath
	cmd := c()
	cmd.SetArgs(args)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	return cmd.Execute()
}

func (f *packFixture) mustRun(c func() *cobra.Command, args ...string) {
	f.t.Helper()
	if err := f.run(c, args...); err != nil {
		f.t.Fatalf("%v: %v", args, err)
	}
}

// locked returns the lock entry for namespace/name, or nil.
func (f *packFixture) locked(name string) *pack.LockEntry {
	f.t.Helper()
	lock, err := pack.LoadLock(f.lockPath)
	if err != nil {
		f.t.Fatal(err)
	}
	return lock.Find(f.host + "/" + name)
}

func cachedPacks(t *testing.T) int {
	t.Helper()
	root, err := pack.PacksRoot()
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(root)
	return len(entries)
}

// TestAdHocFetchDoesNotRepinDeclaredPack is the regression test for
// `mockly fetch <ref>` (no --save) of a pack mockly.yaml declares replacing
// that pack's lock entry, after which the next plain run saw a "tag edit",
// re-resolved the declared range and silently moved to the newest version.
func TestAdHocFetchDoesNotRepinDeclaredPack(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:^1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustRun(fetchCmd)
	pinned := *f.locked("team/api")
	if pinned.ResolvedTag != "1.0.0" {
		t.Fatalf("setup: %+v", pinned)
	}
	f.publish("team/api:1.1.0", "/x")
	f.publish("team/api:1.2.0", "/x")
	f.publish("team/other:1.0.0", "/x")
	config := readFile(t, f.cfgPath)

	f.mustRun(fetchCmd, f.host+"/team/api:1.1.0")
	if got := *f.locked("team/api"); got != pinned {
		t.Fatalf("ad-hoc fetch rewrote the declared pack's lock entry: %+v, want %+v", got, pinned)
	}
	if n := cachedPacks(t); n != 2 {
		t.Fatalf("cache holds %d packs, want 1.0.0 and the ad-hoc 1.1.0", n)
	}

	// The project is exactly where it was: still 1.0.0, not 1.2.0.
	f.mustRun(fetchCmd)
	if got := *f.locked("team/api"); got != pinned {
		t.Fatalf("after a plain fetch: %+v, want %+v", got, pinned)
	}

	// An undeclared pack is only cached, not recorded in mockly.lock (and,
	// sharing team/api's port and path, was not conflict-checked against it).
	lock := readFile(t, f.lockPath)
	f.mustRun(fetchCmd, f.host+"/team/other:1.0.0")
	if e := f.locked("team/other"); e != nil {
		t.Fatalf("ad-hoc fetch of an undeclared pack pinned it: %+v", e)
	}
	if n := cachedPacks(t); n != 3 {
		t.Fatalf("cache holds %d packs, want team/other cached too", n)
	}
	if got := readFile(t, f.lockPath); got != lock {
		t.Fatalf("fetch without --save changed mockly.lock:\n%s", got)
	}
	if got := readFile(t, f.cfgPath); got != config {
		t.Fatalf("fetch without --save changed mockly.yaml:\n%s", got)
	}
}

// TestAdHocFetchOfUndeclaredPackDoesNotCreateLock: trying a pack out leaves
// no mockly.lock behind in a project that has none.
func TestAdHocFetchOfUndeclaredPackDoesNotCreateLock(t *testing.T) {
	f := newPackFixture(t, "protocols:\n  http:\n    enabled: true\n    port: 9999\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustRun(fetchCmd, f.host+"/team/api:^1.0.0")
	if _, err := os.Stat(f.lockPath); !os.IsNotExist(err) {
		t.Fatalf("mockly.lock was created for an ad-hoc fetch (stat err = %v)", err)
	}
	if n := cachedPacks(t); n != 1 {
		t.Fatalf("cache holds %d packs, want 1", n)
	}
}

// TestFetchAndUpdateDropUndeclaredLockEntries: a pack removed from packs:
// (or an extra an earlier version recorded) loses its lock entry on the next
// fetch or update, and only then — start leaves the lock alone.
func TestFetchAndUpdateDropUndeclaredLockEntries(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:^1.0.0\n  - ref: HOST/team/old:1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.publish("team/old:1.0.0", "/y")
	f.mustRun(fetchCmd)
	if f.locked("team/old") == nil {
		t.Fatal("setup: team/old not pinned")
	}
	keep := *f.locked("team/api")

	writeTestFile(t, f.cfgPath, "packs:\n  - ref: "+f.host+"/team/api:^1.0.0\n")
	_, stderr := captureOutput(t, func() { f.mustRun(fetchCmd) })
	if e := f.locked("team/old"); e != nil {
		t.Fatalf("fetch kept the entry of a pack no longer declared: %+v", e)
	}
	if got := *f.locked("team/api"); got != keep {
		t.Fatalf("fetch changed the declared pack's entry: %+v, want %+v", got, keep)
	}
	if !strings.Contains(stderr, "dropped "+f.host+"/team/old") {
		t.Fatalf("the dropped entry was not reported:\n%s", stderr)
	}

	// An extra written by an earlier version: update drops it too.
	lock, err := pack.LoadLock(f.lockPath)
	if err != nil {
		t.Fatal(err)
	}
	extra := keep
	extra.Ref = f.host + "/team/extra"
	lock.Upsert(extra)
	if err := lock.Save(f.lockPath); err != nil {
		t.Fatal(err)
	}
	f.mustRun(updateCmd)
	if e := f.locked("team/extra"); e != nil {
		t.Fatalf("update kept an undeclared entry: %+v", e)
	}

	// With nothing declared any more, fetch empties the lock.
	writeTestFile(t, f.cfgPath, "protocols: {}\n")
	f.mustRun(fetchCmd)
	if e := f.locked("team/api"); e != nil {
		t.Fatalf("fetch with no packs declared kept %+v", e)
	}
}

func TestAdHocFetchOfDeclaredPackDoesNotCreateLock(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:^1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustRun(fetchCmd, f.host+"/team/api:1.0.0")
	if _, err := os.Stat(f.lockPath); !os.IsNotExist(err) {
		t.Fatalf("mockly.lock was created with nothing to record (stat err = %v)", err)
	}
}

// TestFetchSaveChecksConflictsBeforeSaving is the regression test for
// `fetch <ref> --save` skipping the conflict check and writing a ref into
// mockly.yaml that made the very next run fail.
func TestFetchSaveChecksConflictsBeforeSaving(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:^1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.publish("team/clash:1.0.0", "/x") // same port, same path
	f.publish("team/fine:1.0.0", "/y")
	f.mustRun(fetchCmd)
	config, lock := readFile(t, f.cfgPath), readFile(t, f.lockPath)

	err := f.run(fetchCmd, f.host+"/team/clash:1.0.0", "--save")
	if err == nil || !strings.Contains(err.Error(), "/x") || !strings.Contains(err.Error(), "team/clash") {
		t.Fatalf("err = %v, want a conflict on /x naming team/clash", err)
	}
	if got := readFile(t, f.cfgPath); got != config {
		t.Fatalf("a rejected --save changed mockly.yaml:\n%s", got)
	}
	if got := readFile(t, f.lockPath); got != lock {
		t.Fatalf("a rejected --save changed mockly.lock:\n%s", got)
	}

	// The local config counts too.
	writeTestFile(t, f.cfgPath, config+"protocols:\n  grpc:\n    enabled: true\n    port: 8080\n")
	if err := f.run(fetchCmd, f.host+"/team/fine:1.0.0", "--save"); err == nil || !strings.Contains(err.Error(), "port 8080") {
		t.Fatalf("err = %v, want a port 8080 conflict with the local config", err)
	}
	writeTestFile(t, f.cfgPath, config)

	// A pack that fits is saved and locked, and the project still fetches.
	f.mustRun(fetchCmd, f.host+"/team/fine:1.0.0", "--save")
	if got := readFile(t, f.cfgPath); !strings.Contains(got, "- ref: "+f.host+"/team/fine:1.0.0") {
		t.Fatalf("--save did not add the ref:\n%s", got)
	}
	if e := f.locked("team/fine"); e == nil || e.ResolvedTag != "1.0.0" {
		t.Fatalf("lock entry = %+v", e)
	}
	f.mustRun(fetchCmd)
}

// TestFetchSaveWithBarePacksKey is the regression test for --save failing
// with "packs: is not a list" on a bare "packs:" key — after mockly.lock had
// already been written.
func TestFetchSaveWithBarePacksKey(t *testing.T) {
	f := newPackFixture(t, "# project mocks\npacks: # none yet\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustRun(fetchCmd, f.host+"/team/api:1.0.0", "--save")
	got := readFile(t, f.cfgPath)
	for _, want := range []string{"# project mocks", "# none yet", "- ref: " + f.host + "/team/api:1.0.0"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if e := f.locked("team/api"); e == nil || e.Tag != "1.0.0" {
		t.Fatalf("lock entry = %+v", e)
	}
	f.mustRun(fetchCmd)
}

// TestFetchSaveWritesNothingWhenConfigCannotBeEdited: a mockly.yaml that
// --save can't edit must fail the command before mockly.lock is written, so
// the two never disagree.
func TestFetchSaveWritesNothingWhenConfigCannotBeEdited(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.publish("team/fine:1.0.0", "/y")
	f.mustRun(fetchCmd)
	lock := readFile(t, f.lockPath)

	if err := f.run(fetchCmd, "not a ref", "--save"); err == nil {
		t.Fatal("expected an error for an unparseable ref")
	}
	if err := f.run(fetchCmd, f.host+"/team/fine:1.0.0", f.host+"/team/missing:1.0.0", "--save"); err == nil {
		t.Fatal("expected an error for a pack the registry doesn't have")
	}
	if got := readFile(t, f.cfgPath); strings.Contains(got, "team/fine") {
		t.Fatalf("a failed --save changed mockly.yaml:\n%s", got)
	}
	if got := readFile(t, f.lockPath); got != lock {
		t.Fatalf("a failed --save changed mockly.lock:\n%s", got)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadEffectiveConfigMergesPacks(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	layout := pack.Layout{Root: t.TempDir()}
	srv := httptest.NewServer(http.FileServer(http.Dir(layout.Root)))
	host := strings.TrimPrefix(srv.URL, "http://")

	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "pack.yaml"), "description: d\n")
	writeTestFile(t, filepath.Join(src, "mockly.yaml"),
		"protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n      - id: from-pack\n        request: {method: GET, path: /x}\n        response: {status: 200, body: pack}\n")
	ref, err := pack.ParseReference(host + "/team/api:1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	res, err := pack.Build(src, ref, pack.BuildOptions{OutputPath: filepath.Join(src, "p.tgz")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := layout.Publish(ref, []byte(readFile(t, res.TarballPath)), time.Now()); err != nil {
		t.Fatal(err)
	}

	proj := t.TempDir()
	cfgPath := filepath.Join(proj, "mockly.yaml")
	writeTestFile(t, cfgPath, "protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n      - id: local\n        request: {method: GET, path: /local}\n        response: {status: 200}\npacks:\n  - ref: "+host+"/team/api:^1.0.0\n    path_prefix: /api\n")

	ctx := context.Background()
	if _, err := loadEffectiveConfig(ctx, cfgPath, pack.InstallOptions{Mode: pack.ModeFrozen}); err == nil {
		t.Fatal("--frozen-lockfile with no mockly.lock must fail")
	}

	cfg, err := loadEffectiveConfig(ctx, cfgPath, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{}
	for _, m := range cfg.Protocols.HTTP.Mocks {
		paths[m.ID] = m.Request.DisplayPath()
	}
	if paths["local"] != "/local" || paths["from-pack"] != "/api/x" {
		t.Fatalf("merged mocks = %v", paths)
	}
	if _, err := os.Stat(filepath.Join(proj, pack.LockFileName)); err != nil {
		t.Fatalf("mockly.lock not written: %v", err)
	}

	// A --watch reload is offline + frozen: works with the registry gone.
	srv.Close()
	if _, err := testReload(t, cfgPath, false); err != nil {
		t.Fatalf("offline reload: %v", err)
	}
}

// captureStderr runs fn and returns what it wrote to os.Stderr.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	done := make(chan string)
	go func() {
		data, _ := io.ReadAll(r)
		done <- string(data)
	}()
	fn()
	os.Stderr = old
	w.Close() //nolint:errcheck,gosec
	return <-done
}

// TestDamagedLockIsAnErrorForEveryCommand is the regression test for a lock
// truncated to zero bytes making the next `mockly fetch` resolve ^1.0.0 from
// 1.0.0 to 1.9.0 without a word: a lock file that exists but is empty, cut
// short or otherwise not a lock stops every command, and is left as it is.
func TestDamagedLockIsAnErrorForEveryCommand(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:^1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustRun(fetchCmd)
	good := readFile(t, f.lockPath)
	if f.locked("team/api").ResolvedTag != "1.0.0" {
		t.Fatal("fixture: not pinned at 1.0.0")
	}
	f.publish("team/api:1.9.0", "/x")

	for name, content := range map[string]string{
		"zero bytes":         "",
		"white space":        "\n\n",
		"cut in the middle":  good[:len(good)/2],
		"cut before the end": good[:strings.Index(good, "# End")],
		"an unknown key":     "foo: bar\n",
	} {
		t.Run(name, func(t *testing.T) {
			writeTestFile(t, f.lockPath, content)
			for cmdName, run := range map[string]func() error{
				"fetch":        func() error { return f.run(fetchCmd) },
				"update":       func() error { return f.run(updateCmd) },
				"fetch <ref>":  func() error { return f.run(fetchCmd, f.host+"/team/api:1.9.0") },
				"fetch --save": func() error { return f.run(fetchCmd, f.host+"/team/api:1.9.0", "--save") },
				"update <ref>": func() error { return f.run(updateCmd, f.host+"/team/api") },
			} {
				err := run()
				if !errors.Is(err, pack.ErrLockDamaged) {
					t.Fatalf("%s: err = %v, want the damaged lock reported", cmdName, err)
				}
				if !strings.Contains(err.Error(), f.lockPath) || !strings.Contains(err.Error(), "restore it from version control, or delete it and run `mockly fetch`") {
					t.Fatalf("%s: err = %v, want it to name the file and say how to recover", cmdName, err)
				}
				if got := readFile(t, f.lockPath); got != content {
					t.Fatalf("%s rewrote the damaged lock:\n%s", cmdName, got)
				}
			}
			if got := readFile(t, f.cfgPath); strings.Contains(got, "1.9.0") {
				t.Fatalf("mockly.yaml was edited:\n%s", got)
			}
		})
	}

	// Following the advice works: restoring the lock keeps the pin ...
	writeTestFile(t, f.lockPath, good)
	f.mustRun(fetchCmd)
	if tag := f.locked("team/api").ResolvedTag; tag != "1.0.0" {
		t.Fatalf("restored lock: resolved %s, want it still pinned at 1.0.0", tag)
	}
	// ... and deleting it re-pins, which is then the user's decision.
	if err := os.Remove(f.lockPath); err != nil {
		t.Fatal(err)
	}
	f.mustRun(fetchCmd)
	if tag := f.locked("team/api").ResolvedTag; tag != "1.9.0" {
		t.Fatalf("deleted lock: resolved %s, want 1.9.0", tag)
	}
}

// TestEmptyLockWithoutDeclaredPacksIsNoLock: where nothing is declared an
// empty mockly.lock has nothing to pin, and is not in anybody's way.
func TestEmptyLockWithoutDeclaredPacksIsNoLock(t *testing.T) {
	f := newPackFixture(t, "protocols:\n  http:\n    enabled: true\n    port: 8080\n")
	f.publish("team/api:1.0.0", "/x")
	writeTestFile(t, f.lockPath, "")
	f.mustRun(fetchCmd)
	if got := readFile(t, f.lockPath); got != "" {
		t.Fatalf("`mockly fetch` with nothing declared wrote the lock: %q", got)
	}
	// An ad-hoc fetch only caches the pack: the empty lock stays as it is.
	f.mustRun(fetchCmd, f.host+"/team/api:1.0.0")
	if got := readFile(t, f.lockPath); got != "" {
		t.Fatalf("an ad-hoc fetch wrote the lock: %q", got)
	}
	// A lock that is damaged rather than empty is an error even then.
	writeTestFile(t, f.lockPath, "version: 1\npacks: []\n")
	if err := f.run(fetchCmd, f.host+"/team/api:1.0.0"); !errors.Is(err, pack.ErrLockDamaged) {
		t.Fatalf("err = %v", err)
	}
}

// TestCommandsPrintTheInstallersNotes: the notes the installer makes about
// changes to an existing lock reach the user (on stderr).
func TestCommandsPrintTheInstallersNotes(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:^1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.publish("team/web:1.0.0", "/y")
	if out := captureStderr(t, func() { f.mustRun(fetchCmd) }); strings.Contains(out, "note:") {
		t.Fatalf("creating the lock printed %q", out)
	}
	// A second pack is declared: pinning it in the existing lock is noted.
	writeTestFile(t, f.cfgPath, strings.ReplaceAll("packs:\n  - ref: HOST/team/api:^1.0.0\n  - ref: HOST/team/web:^1.0.0\n    port_offset: 100\n", "HOST", f.host))
	out := captureStderr(t, func() { f.mustRun(fetchCmd) })
	if want := "note: mockly.lock: pinned " + f.host + "/team/web at 1.0.0\n"; !strings.Contains(out, want) {
		t.Fatalf("stderr = %q, want %q", out, want)
	}
	// And a version that moves, on update.
	f.publish("team/api:1.1.0", "/x")
	out = captureStderr(t, func() { f.mustRun(updateCmd) })
	if want := "note: mockly.lock: " + f.host + "/team/api: 1.0.0 → 1.1.0\n"; !strings.Contains(out, want) {
		t.Fatalf("stderr = %q, want %q", out, want)
	}
}

// TestCacheCleanRemovesPacksBuildsAndLocks: all three trees go, the lock
// files included.
func TestCacheCleanRemovesPacksBuildsAndLocks(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:^1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	f.mustRun(fetchCmd)
	// A local build, in the build store.
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "pack.yaml"), "description: d\n")
	writeTestFile(t, filepath.Join(src, "mockly.yaml"), "protocols:\n  http:\n    enabled: true\n    port: 8080\n")
	f.mustRun(packCmd, src, "-t", "reg.example/team/built:1.0.0")

	roots := map[string]func() (string, error){"packs": pack.PacksRoot, "builds": pack.BuildsRoot, "locks": pack.LocksRoot}
	for name, root := range roots {
		dir, err := root()
		if err != nil {
			t.Fatal(err)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) == 0 {
			t.Fatalf("fixture: %s (%s) is empty before the clean: %v", name, dir, err)
		}
	}
	f.mustRun(cacheCmd, "clean")
	for name, root := range roots {
		dir, _ := root()
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("after `mockly cache clean` the %s directory %s is still there (stat: %v)", name, dir, err)
		}
	}
	// The cache works again afterwards.
	f.mustRun(fetchCmd)
	if cachedPacks(t) != 1 {
		t.Fatalf("%d packs cached after re-fetching", cachedPacks(t))
	}
}

// TestOfflineNeverTouchesTheNetwork: `mockly fetch --offline` and what
// `mockly start --offline` loads (with or without --frozen-lockfile) take
// packs from mockly.lock and the cache only, and name the pack they can't
// provide.
func TestOfflineNeverTouchesTheNetwork(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:^1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	if startCmd().Flags().Lookup("offline") == nil {
		t.Fatal("mockly start has no --offline")
	}
	load := func(mode pack.Mode) error {
		cfgFile = f.cfgPath
		proj, err := loadEffectiveProject(context.Background(), f.cfgPath, offlineOptions(pack.InstallOptions{Mode: mode}, true))
		if err == nil {
			t.Cleanup(func() { proj.Close() }) //nolint:errcheck,gosec // test
		}
		return err
	}
	wantOffline := func(err error, what string) {
		t.Helper()
		var missing *pack.NotAvailableOfflineError
		if !errors.As(err, &missing) || !strings.Contains(err.Error(), f.host+"/team/api") ||
			!strings.Contains(err.Error(), what) || !strings.Contains(err.Error(), "--offline") {
			t.Fatalf("err = %v, want one naming the pack, %q and --offline", err, what)
		}
	}

	// Nothing pinned yet.
	wantOffline(f.run(fetchCmd, "--offline"), "not pinned")
	wantOffline(load(pack.ModeLocked), "not pinned")
	if _, err := os.Stat(f.lockPath); !os.IsNotExist(err) {
		t.Fatalf("an offline fetch created mockly.lock (stat err = %v)", err)
	}
	if n := f.requests.Load(); n != 0 {
		t.Fatalf("%d registry requests while offline", n)
	}

	// Pinned and cached: fine, and still no request.
	f.mustRun(fetchCmd)
	f.requests.Store(0)
	f.mustRun(fetchCmd, "--offline")
	for _, mode := range []pack.Mode{pack.ModeLocked, pack.ModeFrozen} {
		if err := load(mode); err != nil {
			t.Fatalf("mode %d: %v", mode, err)
		}
	}

	// Pinned but not cached: --offline fails where --frozen-lockfile alone
	// would download.
	root, err := pack.PacksRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	wantOffline(f.run(fetchCmd, "--offline"), "not in the local cache")
	wantOffline(load(pack.ModeFrozen), "not in the local cache")
	if n := f.requests.Load(); n != 0 {
		t.Fatalf("%d registry requests while offline", n)
	}

	if err := f.run(fetchCmd, f.host+"/team/api:1.0.0", "--save", "--offline"); err == nil || !strings.Contains(err.Error(), "--offline") {
		t.Fatalf("--save --offline: %v", err)
	}
}
