package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
)

// syncBuffer is a bytes.Buffer that can be read while it is written to.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// watchRun is a watchConfig running for a test, with what it applied and
// printed so far.
type watchRun struct {
	t              *testing.T
	applied        atomic.Int64
	last           atomic.Pointer[config.Config]
	stdout, stderr syncBuffer
	stop           func() // stops the watcher and waits until it has returned
}

// testReload is reloadConfig for a test: what it loads is closed when the
// test ends, before its temporary directories are removed. A frozen load holds
// a snapshot lock file open, and Windows can't delete an open file.
func testReload(t *testing.T, path string, frozen bool) (*loadedConfig, error) {
	t.Helper()
	l, err := reloadConfig(path, frozen)
	t.Cleanup(func() { l.Close() }) //nolint:errcheck,gosec // test; Close is safe on nil
	return l, err
}

// startWatching starts watchConfig on path, as started from the config that
// is there now, and returns once it is watching. Its output is captured
// (os.Stdout and os.Stderr are redirected until stop) and can be read while
// it runs. The watcher is stopped, and waited for, when the test ends.
func startWatching(t *testing.T, path string, frozen bool) *watchRun {
	t.Helper()
	running, err := reloadConfig(path, frozen)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { running.Close() }) //nolint:errcheck,gosec // test
	return startWatchingFrom(t, path, running.Config, frozen)
}

// startWatchingFrom is startWatching for an instance that runs running.
func startWatchingFrom(t *testing.T, path string, running *config.Config, frozen bool) *watchRun {
	t.Helper()
	w := &watchRun{t: t}

	var copied sync.WaitGroup
	redirect := func(target **os.File, to io.Writer) (restore func()) {
		r, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		orig := *target
		*target = pw
		copied.Add(1)
		go func() {
			defer copied.Done()
			_, _ = io.Copy(to, r)
		}()
		return func() {
			*target = orig
			pw.Close() //nolint:errcheck,gosec // test pipe
		}
	}
	restoreOut, restoreErr := redirect(&os.Stdout, &w.stdout), redirect(&os.Stderr, &w.stderr)

	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		served := newServedConfigs(nil)
		defer served.closeAll() //nolint:errcheck // test
		_ = watchConfig(ctx, path, running, frozen, func(cfg *loadedConfig) {
			w.last.Store(cfg.Config)
			w.applied.Add(1)
			served.swap(cfg)
		})
	}()
	var once sync.Once
	w.stop = func() {
		once.Do(func() {
			cancel()
			<-returned
			restoreOut()
			restoreErr()
			copied.Wait()
		})
	}
	t.Cleanup(w.stop)
	w.waitOutput(&w.stdout, "Watching config")
	return w
}

// waitOutput waits until the watcher has printed want.
func (w *watchRun) waitOutput(out *syncBuffer, want string) {
	w.t.Helper()
	deadline := time.Now().Add(time.Minute) // generous: CI machines stall
	for !strings.Contains(out.String(), want) {
		if time.Now().After(deadline) {
			w.stop()
			w.t.Fatalf("the watcher never printed %q\nstdout: %s\nstderr: %s", want, w.stdout.String(), w.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitApplied waits for the n-th applied reload and returns its config.
func (w *watchRun) waitApplied(n int64, what string) *config.Config {
	w.t.Helper()
	deadline := time.Now().Add(time.Minute) // generous: CI machines stall
	for w.applied.Load() < n {
		if time.Now().After(deadline) {
			w.stop()
			w.t.Fatalf("%s: %d reload(s) applied, want %d\nstderr: %s", what, w.applied.Load(), n, w.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	return w.last.Load()
}

// settled reports the number of applied reloads once no more can be on the
// way (the debounce is 200ms).
func (w *watchRun) settled() int64 { return settles(&w.applied) }

func httpMockPaths(cfg *config.Config) string {
	var paths []string
	for _, m := range cfg.Protocols.HTTP.Mocks {
		paths = append(paths, m.Request.Path)
	}
	return strings.Join(paths, " ")
}

const watchedHTTP = "protocols:\n  http:\n    enabled: true\n    port: 8080\n"

func watchedMock(id string) string {
	return "protocols:\n  http:\n    mocks:\n      - id: " + id + "\n        request: {method: GET, path: /" + id + "}\n        response: {status: 200}\n"
}

func mkdirAll(t *testing.T, parts ...string) string {
	t.Helper()
	dir := filepath.Join(parts...)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}
}

// TestWatchReloadsOnConfigMapSymlinkSwap is the regression test for a
// config mounted from a Kubernetes ConfigMap never reloading: the kubelet
// updates the mount by swapping the "..data" symlink, so no event ever names
// mockly.yaml — only dot-files, which were discarded as temp files.
func TestWatchReloadsOnConfigMapSymlinkSwap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SKIPPED: this is the kubelet's Linux atomic writer; on Windows a rename cannot replace an existing directory symlink, so the swap itself cannot be done")
	}
	mount := t.TempDir()
	publish := func(version, id string, removeOld bool) {
		t.Helper()
		// What the kubelet's atomic writer does: a new timestamped
		// directory, a new symlink to it, renamed over ..data; then the
		// old directory is removed.
		old, _ := os.Readlink(filepath.Join(mount, "..data"))
		writeFile(t, mkdirAll(t, mount, version), "mockly.yaml", watchedHTTP+"    mocks:\n      - id: "+id+"\n        request: {method: GET, path: /"+id+"}\n        response: {status: 200}\n")
		symlink(t, version, filepath.Join(mount, "..data_tmp"))
		if err := os.Rename(filepath.Join(mount, "..data_tmp"), filepath.Join(mount, "..data")); err != nil {
			t.Fatal(err)
		}
		if old != "" && removeOld {
			if err := os.RemoveAll(filepath.Join(mount, old)); err != nil {
				t.Fatal(err)
			}
		}
	}
	publish("..2024_01_01_00_00_00.000000001", "v1", true)
	symlink(t, filepath.Join("..data", "mockly.yaml"), filepath.Join(mount, "mockly.yaml"))
	path := filepath.Join(mount, "mockly.yaml")
	w := startWatching(t, path, false)

	publish("..2024_02_02_00_00_00.000000002", "v2", true)
	if got := httpMockPaths(w.waitApplied(1, "first ..data swap")); got != "/v2" {
		t.Fatalf("after the swap the mocks are %q, want /v2", got)
	}
	if n := w.settled(); n != 1 {
		t.Fatalf("%d reloads for one swap, want 1", n)
	}
	// And again: the watcher has to have followed the config to where it
	// lives now.
	publish("..2024_03_03_00_00_00.000000003", "v3", true)
	if got := httpMockPaths(w.waitApplied(2, "second ..data swap")); got != "/v3" {
		t.Fatalf("after the second swap the mocks are %q, want /v3", got)
	}
	// A swap that leaves the old directory behind (as other symlink-swapping
	// deployers do): nothing at all happens to a file the config was loaded
	// from — it is just not the file behind mockly.yaml any more.
	w.settled()
	publish("..2024_04_04_00_00_00.000000004", "v4", false)
	if got := httpMockPaths(w.waitApplied(3, "swap that keeps the old directory")); got != "/v4" {
		t.Fatalf("after the third swap the mocks are %q, want /v4", got)
	}
}

// TestWatchReloadsWhenSymlinkTargetIsEdited: a config that is a symlink to
// a file in another directory, edited where it really is.
func TestWatchReloadsWhenSymlinkTargetIsEdited(t *testing.T) {
	dir, elsewhere := t.TempDir(), t.TempDir()
	real := writeFile(t, elsewhere, "real.yaml", watchedHTTP)
	path := filepath.Join(dir, "mockly.yaml")
	symlink(t, real, path)
	w := startWatching(t, path, false)

	writeFile(t, elsewhere, "real.yaml", watchedHTTP+"# edited\n")
	w.waitApplied(1, "edit of the symlink's target")
}

// TestWatchReloadsOnSpecChange is the regression test for an edit to a
// spec the config references (openapi:/asyncapi:/proto:) not reloading —
// wherever the spec is: before, only one that happened to sit in the same
// directory as a config file did, as a side effect of reloading on any
// event there.
func TestWatchReloadsOnSpecChange(t *testing.T) {
	dir := t.TempDir()
	specs := mkdirAll(t, dir, "specs")
	openapi := func(path string) string {
		return "openapi: 3.0.0\ninfo: {title: t, version: \"1\"}\npaths:\n  " + path + ":\n    get:\n      responses:\n        \"200\": {description: ok}\n"
	}
	asyncapi := func(topic string) string {
		return "asyncapi: 3.0.0\ninfo: {title: t, version: 1.0.0}\nservers:\n  k: {host: \"kafka:9092\", protocol: kafka}\nchannels:\n  c:\n    address: " + topic + "\n    servers: [{$ref: '#/servers/k'}]\n    messages:\n      m: {payload: {type: object}}\noperations:\n  send:\n    action: send\n    channel: {$ref: '#/channels/c'}\n"
	}
	proto := func(rpc string) string {
		return "syntax = \"proto3\";\npackage users.v1;\nimport \"types.proto\";\nservice Users {\n  rpc " + rpc + " (Req) returns (Reply);\n}\n"
	}
	types := "syntax = \"proto3\";\npackage users.v1;\nmessage Req { string id = 1; }\nmessage Reply { string id = 1; }\n"
	writeFile(t, specs, "api.yml", openapi("/one"))
	writeFile(t, specs, "events.yml", asyncapi("orders.one"))
	writeFile(t, specs, "users.proto", proto("GetOne"))
	writeFile(t, specs, "types.proto", types)
	path := writeFile(t, dir, "mockly.yaml", watchedHTTP+"    openapi: specs/api.yml\n"+
		"  kafka:\n    enabled: true\n    port: 9092\n    asyncapi: specs/events.yml\n"+
		"  grpc:\n    enabled: true\n    port: 50051\n    services:\n      - proto: specs/users.proto\n")
	w := startWatching(t, path, false)

	writeFile(t, specs, "api.yml", openapi("/two"))
	if got := httpMockPaths(w.waitApplied(1, "edit of the openapi spec")); got != "/two" {
		t.Fatalf("after the openapi edit the mocks are %q, want /two", got)
	}
	w.settled()
	writeFile(t, specs, "events.yml", asyncapi("orders.two"))
	if got := w.waitApplied(2, "edit of the asyncapi spec").Protocols.Kafka.Mocks; len(got) != 1 || got[0].Topic != "orders.two" {
		t.Fatalf("after the asyncapi edit the kafka mocks are %+v, want one for orders.two", got)
	}
	w.settled()
	writeFile(t, specs, "users.proto", proto("GetTwo"))
	if got := w.waitApplied(3, "edit of the proto").Protocols.GRPC.Services[0].Mocks; len(got) != 1 || got[0].Method != "GetTwo" {
		t.Fatalf("after the proto edit the grpc mocks are %+v, want one for GetTwo", got)
	}
	w.settled()
	// A file the proto imports is one the config is loaded from, too.
	writeFile(t, specs, "types.proto", types+"// edited\n")
	w.waitApplied(4, "edit of a file the proto imports")

	// Something else in the specs' directory is not.
	w.settled()
	writeFile(t, specs, "other.yml", openapi("/other"))
	writeFile(t, specs, "other.yml", openapi("/other2"))
	if n := w.settled(); n != 4 {
		t.Fatalf("%d reloads applied, want 4: a file the config does not reference reloaded it", n)
	}
}

// TestWatchBodyFilesAndDirs: a body.dir is expanded into one mock per file
// when the config is loaded, so a file added to it (or removed) reloads;
// the content of body files is read on every request, so an edit needs no
// reload — and gets none, because a reload resets every mock's call count.
func TestWatchBodyFilesAndDirs(t *testing.T) {
	dir := t.TempDir()
	site := mkdirAll(t, dir, "site", "css")
	writeFile(t, dir, "page.txt", "one")
	writeFile(t, site, "a.css", "a")
	path := writeFile(t, dir, "mockly.yaml", watchedHTTP+"    mocks:\n"+
		"      - id: page\n        request: {method: GET, path: /page}\n        response: {status: 200, body: {file: page.txt}}\n"+
		"      - id: site\n        request: {method: GET, path: /site}\n        response: {status: 200, body: {dir: site}}\n")
	w := startWatching(t, path, false)

	writeFile(t, site, "b.css", "b")
	if got := httpMockPaths(w.waitApplied(1, "file added to a body.dir")); got != "/page /site/css/a.css /site/css/b.css" {
		t.Fatalf("mocks after adding a file to the body.dir: %q", got)
	}
	w.settled()
	writeFile(t, mkdirAll(t, dir, "site", "js"), "app.js", "x")
	if got := httpMockPaths(w.waitApplied(2, "directory added to a body.dir")); got != "/page /site/css/a.css /site/css/b.css /site/js/app.js" {
		t.Fatalf("mocks after adding a directory to the body.dir: %q", got)
	}
	w.settled()
	if err := os.Remove(filepath.Join(site, "a.css")); err != nil {
		t.Fatal(err)
	}
	if got := httpMockPaths(w.waitApplied(3, "file removed from a body.dir")); got != "/page /site/css/b.css /site/js/app.js" {
		t.Fatalf("mocks after removing a file from the body.dir: %q", got)
	}
	w.settled()

	// No reload: an edited body (it is served as edited all the same), and
	// what the expansion skips.
	writeFile(t, dir, "page.txt", "two")
	writeFile(t, site, "b.css", "b2")
	writeFile(t, site, ".hidden", "x")
	if n := w.settled(); n != 3 {
		t.Fatalf("%d reloads applied, want 3: an edit of a body file, or a dot-file, reloaded the config", n)
	}
	if body, _, err := w.last.Load().Protocols.HTTP.Mocks[0].Response.Body.Resolve(); err != nil || body != "two" {
		t.Fatalf("body of /page = %q, %v; want the edited file", body, err)
	}
}

// TestWatchPicksUpIncludesNamedLikeTempFiles is the regression test for a
// new include file not being picked up because of its name: the temp-file
// filter hid ".x.yaml" and "a.tmp1.yaml" although the include glob matches
// them and the load merges them.
func TestWatchPicksUpIncludesNamedLikeTempFiles(t *testing.T) {
	dir := t.TempDir()
	extra := mkdirAll(t, dir, "extra")
	writeFile(t, extra, "a.yaml", watchedMock("a"))
	writeFile(t, extra, "z.cfg", watchedMock("z"))
	path := writeFile(t, dir, "mockly.yaml", "include: [\"extra/*.yaml\", \"extra/*.cfg\"]\n"+watchedHTTP)
	w := startWatching(t, path, false)

	var reloads int64
	for _, name := range []string{".x.yaml", "b.tmp1.yaml", "c.yaml.bak.yaml", "4913.yaml", "d.cfg"} {
		id := strings.NewReplacer(".", "", "yaml", "").Replace(name) + "x"
		writeFile(t, extra, name, watchedMock(id))
		reloads++
		cfg := w.waitApplied(reloads, "new include file "+name)
		if !strings.Contains(httpMockPaths(cfg), "/"+id) {
			t.Fatalf("after adding %s the mocks are %q, want /%s among them", name, httpMockPaths(cfg), id)
		}
		w.settled()
		// ... and it is a watched file from then on.
		writeFile(t, extra, name, watchedMock(id+"2"))
		reloads++
		w.waitApplied(reloads, "edit of include file "+name)
		if n := w.settled(); n != reloads {
			t.Fatalf("%d reloads applied after adding and editing %s, want %d", n, name, reloads)
		}
	}

	// What the globs do not match is still nothing.
	for _, name := range []string{".x.yaml.swp", "b.yaml~", ".b.yaml.tmp-9", "4913", "notes.txt"} {
		writeFile(t, extra, name, "x")
		if err := os.Remove(filepath.Join(extra, name)); err != nil {
			t.Fatal(err)
		}
	}
	if n := w.settled(); n != reloads {
		t.Fatalf("temp files next to the includes reloaded the config (%d reload(s))", n-reloads)
	}
}

// TestWatchReportsMissingConfig is the regression test for a deleted config
// being reported as one that "changes what Mockly listens on" (a missing
// config loads as the defaults).
func TestWatchReportsMissingConfig(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "mockly.yaml", watchedHTTP)
	w := startWatching(t, path, false)

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	w.waitOutput(&w.stderr, "error: config file "+path+" is missing; keeping previous config")
	if n := w.settled(); n != 0 {
		t.Fatalf("%d reload(s) applied for a deleted config", n)
	}
	if stderr := w.stderr.String(); strings.Contains(stderr, "listens on") || strings.Contains(stderr, "restart") {
		t.Fatalf("stderr = %q, want only the missing file reported", stderr)
	}

	// Putting it back is a reload like any other.
	writeFile(t, dir, "mockly.yaml", watchedHTTP+"# back\n")
	w.waitApplied(1, "config file put back")
}

// TestWatchStopsBeforeItReturns: everything watchConfig starts ends with
// it. A reload that was still waiting for the debounce when the context
// ended is not applied afterwards.
func TestWatchStopsBeforeItReturns(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "mockly.yaml", watchedHTTP)
	w := startWatching(t, path, false)

	writeFile(t, dir, "mockly.yaml", watchedHTTP+"# edited\n")
	time.Sleep(50 * time.Millisecond) // the event is in, the debounce is running
	w.stop()
	if n := w.settled(); n != 0 {
		t.Fatalf("%d reload(s) applied after watchConfig returned", n)
	}
}
