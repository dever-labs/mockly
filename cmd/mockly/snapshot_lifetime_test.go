package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

// Regression tests for the lifetime of the private snapshots a
// --frozen-lockfile load serves its packs from (pack.ModeFrozen): they must
// exist exactly as long as a config that names their files is served.

// publishFiles publishes namespace/name:tag as a pack made of files
// (relative path -> content; "mockly.yaml" is the entrypoint, pack.yaml is
// added with everything else under include:).
func (f *packFixture) publishFiles(nameTag string, files map[string]string) {
	f.t.Helper()
	dir := f.t.TempDir()
	packYAML := "description: d\n"
	var include []string
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			f.t.Fatal(err)
		}
		writeTestFile(f.t, path, content)
		if name != "mockly.yaml" {
			include = append(include, name)
		}
	}
	if len(include) > 0 {
		packYAML += "include:\n"
		for _, name := range include {
			packYAML += "  - " + name + "\n"
		}
	}
	writeTestFile(f.t, filepath.Join(dir, "pack.yaml"), packYAML)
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

// liveSnapshotSets lists the snapshot sets in the cache: one per Installer
// that has made a frozen install and not been closed.
func liveSnapshotSets(t *testing.T) []string {
	t.Helper()
	root, err := pack.SnapshotsRoot()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, filepath.Join(root, e.Name()))
		}
	}
	return out
}

// waitSnapshotSets waits until there are n live snapshot sets.
func waitSnapshotSets(t *testing.T, n int, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		sets := liveSnapshotSets(t)
		if len(sets) == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %d live snapshot set(s), want %d: %v", what, len(sets), n, sets)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// bodyPackFixture is a project whose pack serves GET /p from a bundled body
// file, pinned in mockly.lock.
func bodyPackFixture(t *testing.T, config string, httpPort int) *packFixture {
	t.Helper()
	f := newPackFixture(t, config)
	f.publishFiles("team/bodies:1.0.0", map[string]string{
		"mockly.yaml":  "protocols:\n  http:\n    enabled: true\n    port: " + fmt.Sprint(httpPort) + "\n    mocks:\n      - id: p\n        request: {method: GET, path: /p}\n        response: {status: 200, body: {file: bodies/p.txt}}\n",
		"bodies/p.txt": "from the pack's body file",
	})
	f.mustRun(fetchCmd)
	return f
}

// packBodyFile is the absolute path cfg serves GET /p's body from: inside
// one of the snapshot sets that exist now.
func packBodyFile(t *testing.T, cfg *loadedConfig) string {
	t.Helper()
	for _, m := range cfg.Protocols.HTTP.Mocks {
		if m.ID != "p" {
			continue
		}
		var found []string
		for _, set := range liveSnapshotSets(t) {
			matches, _ := filepath.Glob(filepath.Join(set, "*", "content", filepath.FromSlash(m.Response.Body.File)))
			found = append(found, matches...)
		}
		if len(found) != 1 {
			t.Fatalf("fixture: the body file %s is in %d snapshots: %v", m.Response.Body.File, len(found), found)
		}
		return found[0]
	}
	t.Fatalf("no mock p in %+v", cfg.Protocols.HTTP.Mocks)
	return ""
}

// TestServedConfigsKeepsReplacedFilesForTheGracePeriod: after a swap the
// replaced config's snapshot (and so a body file a request that matched
// just before is about to read) stays until the grace period is over, and
// closeAll removes everything.
func TestServedConfigsKeepsReplacedFilesForTheGracePeriod(t *testing.T) {
	f := bodyPackFixture(t, "packs:\n  - ref: HOST/team/bodies:1.0.0\n", 8080)
	first, err := reloadConfig(f.cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	body := packBodyFile(t, first)

	old := reloadGrace
	defer func() { reloadGrace = old }()
	reloadGrace = time.Hour
	served := newServedConfigs(first)
	second, err := reloadConfig(f.cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	served.swap(second)
	if got := readFile(t, body); got != "from the pack's body file" {
		t.Fatalf("the replaced config's body file during the grace period: %q", got)
	}
	waitSnapshotSets(t, 2, "during the grace period")
	if err := served.closeAll(); err != nil {
		t.Fatal(err)
	}
	waitSnapshotSets(t, 0, "after closeAll")
	// A config handed over after the shutdown is closed straight away.
	third, err := reloadConfig(f.cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	served.swap(third)
	waitSnapshotSets(t, 0, "a swap after closeAll")
}

// TestFrozenLoadKeepsItsSnapshotFromOtherProcesses is the regression test
// for the Installer of a frozen load being dropped as soon as the load
// returned: once it was garbage-collected its lock on the snapshot was
// released, and the next frozen install by another process — here a
// `mockly config validate --frozen-lockfile` — removed the files the
// running instance serves (body files, TLS cert/key).
func TestFrozenLoadKeepsItsSnapshotFromOtherProcesses(t *testing.T) {
	f := bodyPackFixture(t, "packs:\n  - ref: HOST/team/bodies:1.0.0\n", 8080)
	running, err := reloadConfig(f.cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close() //nolint:errcheck // test
	body := packBodyFile(t, running)
	for i := 0; i < 5; i++ { // finalizers run on their own goroutine
		runtime.GC()
		time.Sleep(20 * time.Millisecond)
	}

	other := startChildCLI(t, "--config", f.cfgPath, "config", "validate", "--frozen-lockfile")
	select {
	case <-other.exited:
	case <-time.After(time.Minute):
		t.Fatal("mockly config validate did not finish")
	}
	if !strings.Contains(readFile(t, other.stdout), "valid") {
		t.Fatalf("fixture: the other process did not validate\nstdout: %s\nstderr: %s", readFile(t, other.stdout), readFile(t, other.stderr))
	}
	if _, err := os.Stat(body); err != nil {
		t.Fatalf("another process's frozen install removed the snapshot the running config serves: %v", err)
	}
	runtime.KeepAlive(running)
}

// TestFrozenWatchSnapshotLifetime runs the real `mockly start --watch
// --frozen-lockfile`: every reload loads the packs into a new snapshot, and
// before this was fixed none was ever removed (one more directory, and one
// more open lock file, per reload). Now the replaced config's snapshot goes
// once its grace period is over (zero here), a reload that is not applied
// leaves nothing behind, the pack's body file is served throughout, and a
// SIGTERM leaves no snapshot at all.
func TestFrozenWatchSnapshotLifetime(t *testing.T) {
	attempt := func(t *testing.T) bool {
		// ports[2] is the API port a refused reload asks for. (It used to
		// be ports[0]+1, which is ports[1] when the OS hands out
		// consecutive ports, as Windows does: the reload then failed on a
		// port conflict instead of being refused as needing a restart.)
		ports := freePorts(t, 3)
		cfg := func(body string) string {
			return fmt.Sprintf("mockly:\n  ui: {enabled: false}\n  api: {port: %d}\nprotocols:\n  http:\n    enabled: true\n    port: %d\n    mocks:\n      - id: local\n        request: {method: GET, path: /local}\n        response: {status: 200, body: %q}\npacks:\n  - ref: HOST/team/bodies:1.0.0\n", ports[0], ports[1], body)
		}
		f := bodyPackFixture(t, cfg("v0"), ports[1])
		t.Setenv(reloadGraceEnv, "0s")
		p := startChildCLI(t, "--config", f.cfgPath, "start", "--watch", "--frozen-lockfile")
		if !p.waitFor("Watching config") {
			if strings.Contains(readFile(t, p.stderr), "address already in use") {
				return false
			}
			t.Fatalf("mockly exited early\nstdout: %s\nstderr: %s", readFile(t, p.stdout), readFile(t, p.stderr))
		}
		get := func(path string) string {
			t.Helper()
			resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", ports[1], path)) //nolint:noctx // test
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close() //nolint:errcheck // test
			data, _ := io.ReadAll(resp.Body)
			return fmt.Sprintf("%d %s", resp.StatusCode, data)
		}
		// The start banner names each pack and what it contributed.
		if out := readFile(t, p.stdout); !strings.Contains(out, "→ Pack              "+f.host+"/team/bodies:1.0.0") {
			t.Errorf("the start banner has no line for the pack:\n%s", out)
		}
		want := "200 from the pack's body file"
		waitSnapshotSets(t, 1, "after the start")
		if got := get("/p"); got != want {
			t.Fatalf("GET /p after the start = %q", got)
		}

		for i := 1; i <= 3; i++ {
			writeTestFile(t, f.cfgPath, strings.ReplaceAll(cfg(fmt.Sprintf("v%d", i)), "HOST", f.host))
			p.waitForCount("Config reloaded", i)
			waitSnapshotSets(t, 1, fmt.Sprintf("after reload %d", i))
			if got := get("/local"); got != fmt.Sprintf("200 v%d", i) {
				t.Fatalf("reload %d not applied: GET /local = %q", i, got)
			}
			if got := get("/p"); got != want {
				t.Fatalf("GET /p after reload %d = %q", i, got)
			}
		}

		// A reload that needs a restart is refused: its snapshot goes, the
		// running config's stays.
		writeTestFile(t, f.cfgPath, strings.ReplaceAll(strings.Replace(cfg("v9"), fmt.Sprintf("api: {port: %d}", ports[0]), fmt.Sprintf("api: {port: %d}", ports[2]), 1), "HOST", f.host))
		p.waitFor("config reload not applied")
		waitSnapshotSets(t, 1, "after a refused reload")
		if got := get("/p"); got != want {
			t.Fatalf("GET /p after a refused reload = %q", got)
		}

		if runtime.GOOS == "windows" {
			return true // no SIGTERM to shut down with
		}
		if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		select {
		case <-p.exited:
		case <-time.After(30 * time.Second):
			t.Fatal("mockly did not exit on SIGTERM")
		}
		waitSnapshotSets(t, 0, "after the shutdown")
		return true
	}
	for try := 1; !attempt(t); try++ {
		if try == 5 {
			t.Fatal("no free ports for mockly to start on, five times in a row")
		}
	}
}

// TestWatchedFilesAreNotSnapshots: the watcher watches what the config is
// loaded from — the main config, mockly.lock, local body files — and never
// a pack's snapshot, which is a private copy nobody edits and which a
// frozen reload moves somewhere new every time.
func TestWatchedFilesAreNotSnapshots(t *testing.T) {
	f := newPackFixture(t, "protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n      - id: local\n        request: {method: GET, path: /local}\n        response: {status: 200, body: {file: local.txt}}\npacks:\n  - ref: HOST/team/bodies:1.0.0\n")
	writeTestFile(t, filepath.Join(filepath.Dir(f.cfgPath), "local.txt"), "local")
	f.publishFiles("team/bodies:1.0.0", map[string]string{
		"mockly.yaml":  "protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n      - id: p\n        request: {method: GET, path: /p}\n        response: {status: 200, body: {file: bodies/p.txt}}\n",
		"bodies/p.txt": "from the pack's body file",
	})
	f.mustRun(fetchCmd)
	running, err := reloadConfig(f.cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close() //nolint:errcheck // test
	st, err := resolveWatch(f.cfgPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := pack.SnapshotsRoot()
	cacheRoot, _ := pack.CacheRoot()
	all := append(append(append([]string(nil), st.content...), st.bodyFiles...), st.bodyDirs...)
	for dir := range st.dirs {
		all = append(all, dir)
	}
	for _, p := range all {
		if strings.HasPrefix(p, root) || strings.HasPrefix(p, cacheRoot) {
			t.Errorf("the watcher watches %s, inside the pack cache", p)
		}
	}
	for _, want := range []string{f.cfgPath, f.lockPath, filepath.Join(filepath.Dir(f.cfgPath), "local.txt")} {
		found := false
		for _, p := range all {
			found = found || p == absClean(want)
		}
		if !found {
			t.Errorf("%s is not watched (watching %v)", want, all)
		}
	}
}

// TestFrozenReloadOfAPackWithTLSIsNotARestart is the regression test for a
// pack's TLS cert/key — rewritten to their absolute paths in the pack, which
// under --frozen-lockfile is a new private snapshot on every load — making
// every frozen reload of such a config "change a setting only read at
// startup" and so be refused. A path into a snapshot is compared by the
// pack content it names; a pack whose content changed still needs a
// restart.
func TestFrozenReloadOfAPackWithTLSIsNotARestart(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/tls:1.0.0\n")
	f.publishFiles("team/tls:1.0.0", map[string]string{
		"mockly.yaml": "protocols:\n  http:\n    enabled: true\n    port: 8443\n    tls: {enabled: true, cert_file: certs/c.pem, key_file: certs/k.pem}\n    mocks:\n      - id: a\n        request: {method: GET, path: /a}\n        response: {status: 200}\n",
		"certs/c.pem": "cert",
		"certs/k.pem": "key",
	})
	f.mustRun(fetchCmd)
	running, err := reloadConfig(f.cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close() //nolint:errcheck // test
	reloaded, err := reloadConfig(f.cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close() //nolint:errcheck // test
	if a, b := running.Protocols.HTTP.TLS.CertFile, reloaded.Protocols.HTTP.TLS.CertFile; a == b {
		t.Fatalf("fixture: both loads serve the cert from %s; the test needs two snapshots", a)
	}
	if why := restartNeeded(running.Config, reloaded.Config); why != "" {
		t.Fatalf("a frozen reload of the same pack needs a restart: %s", why)
	}

	// Other content at the same version is another snapshot sha256: a
	// restart (and in a frozen run it is refused anyway, by the lock).
	if why := restartNeeded(running.Config, reloadedWithOtherCert(t, running)); !strings.Contains(why, "protocols.http.tls.cert_file") {
		t.Fatalf("restartNeeded for a cert from other pack content = %q", why)
	}
}

// reloadedWithOtherCert is cfg with its HTTP cert file moved to a snapshot
// of other pack content.
func reloadedWithOtherCert(t *testing.T, cfg *loadedConfig) *config.Config {
	t.Helper()
	c := *cfg.Config
	h := *c.Protocols.HTTP
	tls := *h.TLS
	sum := strings.Repeat("e", 64)
	dir := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(tls.CertFile)))) // <id>/<n>-<sha>/content/certs/c.pem -> <id>
	tls.CertFile = filepath.Join(dir, "1-"+sum, "content", "certs", "c.pem")
	h.TLS = &tls
	c.Protocols.HTTP = &h
	return &c
}

// tlsOwnServerFixture is a project with a local GraphQL server and a pack
// whose GraphQL block, on a port of its own, serves over TLS from a cert
// and key bundled in the pack: the pack's own server (Config.PackServers).
func tlsOwnServerFixture(t *testing.T) *packFixture {
	t.Helper()
	f := newPackFixture(t, "protocols:\n  graphql:\n    enabled: true\n    port: 4000\n    mocks:\n      - id: local\n        operation_name: Local\n        response: {data: {ok: true}}\npacks:\n  - ref: HOST/team/gqltls:1.0.0\n")
	f.publishFiles("team/gqltls:1.0.0", map[string]string{
		"mockly.yaml": "protocols:\n  graphql:\n    enabled: true\n    port: 4443\n    tls: {enabled: true, cert_file: certs/c.pem, key_file: certs/k.pem}\n    mocks:\n      - id: p\n        operation_name: P\n        response: {data: {ok: true}}\n",
		"certs/c.pem": "cert",
		"certs/k.pem": "key",
	})
	f.mustRun(fetchCmd)
	return f
}

// frozenReloadNeedsNoRestart loads f twice, frozen (two snapshots), and
// requires the second load to be applicable to an instance serving the
// first.
func frozenReloadNeedsNoRestart(t *testing.T, f *packFixture) {
	t.Helper()
	running, err := reloadConfig(f.cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close() //nolint:errcheck // test
	reloaded, err := reloadConfig(f.cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close() //nolint:errcheck // test
	if len(running.PackServers) != 1 || running.PackServers[0].Protocols.GraphQL == nil {
		t.Fatalf("fixture: the pack's GraphQL is not its own server: %+v", running.PackServers)
	}
	a, b := running.PackServers[0].Protocols.GraphQL.TLS.CertFile, reloaded.PackServers[0].Protocols.GraphQL.TLS.CertFile
	if a == b {
		t.Fatalf("fixture: both loads serve the cert from %s; the test needs two snapshots", a)
	}
	if why := restartNeeded(running.Config, reloaded.Config); why != "" {
		t.Fatalf("a frozen reload of a pack's own TLS server needs a restart: %s", why)
	}
}

// TestFrozenReloadOfAPackOwnTLSServerIsNotARestart: the settings of a
// pack's own server are recorded as one value holding JSON-encoded
// settings, so a snapshot path in its TLS cert/key was encoded twice and
// escaped past the snapshot pattern: every frozen reload of such a config
// was refused as a restart.
func TestFrozenReloadOfAPackOwnTLSServerIsNotARestart(t *testing.T) {
	frozenReloadNeedsNoRestart(t, tlsOwnServerFixture(t))
}

// TestFrozenReloadWithACacheRootNeedingJSONEscapes: a cache root with a
// character JSON escapes ("&" is written &) still has its snapshot
// paths recognised, for the pack's own server and for a protocol block the
// pack shares.
func TestFrozenReloadWithACacheRootNeedingJSONEscapes(t *testing.T) {
	f := tlsOwnServerFixture(t)
	root, err := pack.CacheRoot()
	if err != nil {
		t.Fatal(err)
	}
	// "&", "<" and ">" are the characters encoding/json escapes in a
	// string. "<" and ">" can't be in a Windows file name, so there only
	// "&" is tested.
	name := "a&b <c>"
	if runtime.GOOS == "windows" {
		name = "a&b"
	}
	moved := filepath.Join(t.TempDir(), name)
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOCKLY_CACHE_DIR", moved)
	frozenReloadNeedsNoRestart(t, f)
}

// TestServedConfigsCloseAllWaitsForAGraceCloseInFlight: once the grace
// timer of a replaced config has fired, closeAll no longer sees that config
// — and used to return (and the process exit) while the timer was still
// removing its snapshot.
func TestServedConfigsCloseAllWaitsForAGraceCloseInFlight(t *testing.T) {
	f := bodyPackFixture(t, "packs:\n  - ref: HOST/team/bodies:1.0.0\n", 8080)
	first, err := reloadConfig(f.cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := reloadConfig(f.cfgPath, true)
	if err != nil {
		t.Fatal(err)
	}
	oldGrace, oldHook := reloadGrace, retiredCloseHook
	defer func() { reloadGrace, retiredCloseHook = oldGrace, oldHook }()
	reloadGrace = 0
	entered, release := make(chan struct{}), make(chan struct{})
	retiredCloseHook = func() {
		close(entered)
		<-release
	}
	served := newServedConfigs(first)
	served.swap(second)
	<-entered // the grace timer has taken first and is about to close it

	done := make(chan error, 1)
	go func() { done <- served.closeAll() }()
	select {
	case err := <-done:
		t.Fatalf("closeAll returned (%v) while the replaced config was still being closed", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("closeAll did not return once the close in flight finished")
	}
	waitSnapshotSets(t, 0, "after closeAll")
}

// TestResetAfterAFrozenReloadRestoresTheCurrentConfig: POST /api/reset
// restores the mocks of the config being served — the one the last --watch
// reload applied — not the one Mockly started with. Under
// --frozen-lockfile the started-with config's pack snapshot is gone once
// the reload's grace period is over, so restoring it served body files
// that no longer exist; and for any config it undid the reload.
func TestResetAfterAFrozenReloadRestoresTheCurrentConfig(t *testing.T) {
	attempt := func(t *testing.T) bool {
		ports := freePorts(t, 2)
		cfg := func(body string) string {
			return fmt.Sprintf("mockly:\n  ui: {enabled: false}\n  api: {port: %d}\nprotocols:\n  http:\n    enabled: true\n    port: %d\n    mocks:\n      - id: local\n        request: {method: GET, path: /local}\n        response: {status: 200, body: %q}\npacks:\n  - ref: HOST/team/bodies:1.0.0\n", ports[0], ports[1], body)
		}
		f := bodyPackFixture(t, cfg("v0"), ports[1])
		t.Setenv(reloadGraceEnv, "0s")
		p := startChildCLI(t, "--config", f.cfgPath, "start", "--watch", "--frozen-lockfile")
		defer func() {
			p.cmd.Process.Kill() //nolint:errcheck,gosec // test
			<-p.exited
		}()
		if !p.waitFor("Watching config") {
			if strings.Contains(readFile(t, p.stderr), "address already in use") {
				return false
			}
			t.Fatalf("mockly exited early\nstdout: %s\nstderr: %s", readFile(t, p.stdout), readFile(t, p.stderr))
		}
		get := func(path string) string {
			t.Helper()
			resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", ports[1], path)) //nolint:noctx // test
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close() //nolint:errcheck // test
			data, _ := io.ReadAll(resp.Body)
			return fmt.Sprintf("%d %s", resp.StatusCode, data)
		}
		writeTestFile(t, f.cfgPath, strings.ReplaceAll(cfg("v1"), "HOST", f.host))
		p.waitForCount("Config reloaded", 1)
		// The grace period (0s) is over once the started-with config's
		// snapshot is gone.
		waitSnapshotSets(t, 1, "after the reload")

		resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/api/reset", ports[0]), "application/json", nil) //nolint:noctx // test
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close() //nolint:errcheck,gosec // test
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/reset = %d", resp.StatusCode)
		}
		if got, want := get("/p"), "200 from the pack's body file"; got != want {
			t.Errorf("GET /p after the reset = %q, want %q", got, want)
		}
		if got, want := get("/local"), "200 v1"; got != want {
			t.Errorf("GET /local after the reset = %q, want %q (the reloaded mock)", got, want)
		}
		return true
	}
	for try := 1; !attempt(t); try++ {
		if try == 5 {
			t.Fatal("no free ports for mockly to start on, five times in a row")
		}
	}
}
