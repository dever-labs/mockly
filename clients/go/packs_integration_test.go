//go:build integration

package mocklydriver

// End-to-end: a pack published to a local, private `mockly registry serve`
// is pulled in by the driver and served. Needs a real mockly binary in
// MOCKLY_BINARY_PATH (go build -o /tmp/mockly ./cmd/mockly from the repo
// root); run with go test -tags integration.

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func httpGet(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url) //nolint:gosec,noctx
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestIntegration_PackFromLocalRegistry(t *testing.T) {
	bin := os.Getenv("MOCKLY_BINARY_PATH")
	if bin == "" {
		t.Skip("MOCKLY_BINARY_PATH not set")
	}
	dir := t.TempDir()
	t.Setenv("MOCKLY_CACHE_DIR", filepath.Join(dir, "cache"))

	regPort, err := getFreePort()
	if err != nil {
		t.Fatal(err)
	}
	packPort, err := getFreePort()
	if err != nil {
		t.Fatal(err)
	}
	host := fmt.Sprintf("localhost:%d", regPort)
	const token = "e2e-registry-token"
	tokenVar, err := RegistryTokenEnvVar(host)
	if err != nil {
		t.Fatal(err)
	}

	// A private registry: reading a pack needs the token too.
	writeFile(t, filepath.Join(dir, "registry.yaml"), fmt.Sprintf(`listen: "127.0.0.1:%d"
storage: %s
private: true
tokens:
  - name: e2e
    env: E2E_REGISTRY_TOKEN
    publish: ["*"]
`, regPort, filepath.Join(dir, "storage")))
	reg := exec.Command(bin, "registry", "serve", "--config", filepath.Join(dir, "registry.yaml"))
	reg.Env = append(os.Environ(), "E2E_REGISTRY_TOKEN="+token)
	var regOut strings.Builder
	reg.Stdout, reg.Stderr = &regOut, &regOut
	if err := reg.Start(); err != nil {
		t.Fatal(err)
	}
	stopRegistry := func() {
		if reg.Process != nil {
			_ = reg.Process.Kill()
			_ = reg.Wait()
			reg.Process = nil
		}
	}
	t.Cleanup(stopRegistry)
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/readyz", regPort)) //nolint:gosec,noctx
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("registry not ready: %s", regOut.String())
		}
		time.Sleep(100 * time.Millisecond)
	}

	src := filepath.Join(dir, "src")
	writeFile(t, filepath.Join(src, "pack.yaml"), "description: driver e2e pack\n")
	writeFile(t, filepath.Join(src, "mockly.yaml"), fmt.Sprintf(`protocols:
  http:
    enabled: true
    port: %d
    mocks:
      - id: hello
        request: {method: GET, path: /hello}
        response: {status: 200, body: from-pack}
`, packPort))
	pub := exec.Command(bin, "publish", src, "-t", host+"/acme/hello:1.0.0")
	pub.Env = append(os.Environ(), tokenVar+"="+token)
	if out, err := pub.CombinedOutput(); err != nil {
		t.Fatalf("mockly publish: %v\n%s", err, out)
	}

	lock := filepath.Join(dir, "project", "mockly.lock")
	if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	ref := host + "/acme/hello:^1.0.0"

	// 1. Resolve and download with a token; write the lock back.
	s, err := Create(Options{
		Packs:          []string{ref},
		LockFile:       lock,
		UpdateLock:     true,
		RegistryTokens: map[string]string{host: token},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	status, body := httpGet(t, fmt.Sprintf("http://127.0.0.1:%d/hello", packPort))
	if status != 200 || body != "from-pack" {
		t.Errorf("pack mock: %d %q", status, body)
	}
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	locked, err := os.ReadFile(lock)
	if err != nil {
		t.Fatalf("lock not written back: %v", err)
	}
	if !strings.Contains(string(locked), "resolved_tag: 1.0.0") || !strings.Contains(string(locked), "end: true") {
		t.Errorf("unexpected lock:\n%s", locked)
	}
	if strings.Contains(s.stderr.String(), token) {
		t.Error("token appears in mockly's output")
	}

	// 2. Without the registry: frozen + offline, from the lock and the cache.
	stopRegistry()
	s, err = Create(Options{Packs: []string{ref}, LockFile: lock, FrozenLockfile: true, Offline: true})
	if err != nil {
		t.Fatalf("Create (frozen, offline): %v", err)
	}
	defer s.Stop() //nolint:errcheck
	status, body = httpGet(t, fmt.Sprintf("http://127.0.0.1:%d/hello", packPort))
	if status != 200 || body != "from-pack" {
		t.Errorf("pack mock (offline): %d %q", status, body)
	}
	logs, err := s.GetLogs("hello", InPack(host+"/acme/hello"))
	if err != nil || len(logs) != 1 {
		t.Errorf("GetLogs(InPack) = %v, %v; want 1 entry", logs, err)
	}

	// 3. Frozen with no lock fails instead of resolving.
	if _, err := Create(Options{Packs: []string{ref}, LockFile: filepath.Join(dir, "missing.lock"), FrozenLockfile: true}); err == nil {
		t.Error("frozen start without a lock succeeded")
	}
}
