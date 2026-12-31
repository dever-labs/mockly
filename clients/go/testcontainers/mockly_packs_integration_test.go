//go:build integration

package testcontainersmockly

// End-to-end: a pack published to a local `mockly registry serve` and
// fetched into a cache directory on the host is served by the container
// from that cache, with --frozen-lockfile --offline (the container can't
// reach a loopback registry on the host). Needs a host mockly binary in
// MOCKLY_BINARY_PATH to run the registry and fill the cache.

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close() //nolint:errcheck
	return ln.Addr().(*net.TCPAddr).Port
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestIntegration_PackFromCacheOffline(t *testing.T) {
	bin := os.Getenv("MOCKLY_BINARY_PATH")
	if bin == "" {
		t.Skip("MOCKLY_BINARY_PATH not set")
	}
	// Not t.TempDir: the container (UID 65532) writes into the cache, and
	// the test user may not be able to remove what it leaves.
	dir, err := os.MkdirTemp("", "mockly-tc-packs-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cache := filepath.Join(dir, "cache")

	regPort := freePort(t)
	host := fmt.Sprintf("localhost:%d", regPort)
	writeTestFile(t, filepath.Join(dir, "registry.yaml"), fmt.Sprintf(`listen: "127.0.0.1:%d"
storage: %s
tokens:
  - name: e2e
    env: E2E_REGISTRY_TOKEN
    publish: ["*"]
`, regPort, filepath.Join(dir, "storage")))
	reg := exec.Command(bin, "registry", "serve", "--config", filepath.Join(dir, "registry.yaml"))
	reg.Env = append(os.Environ(), "E2E_REGISTRY_TOKEN=tc-e2e-token")
	if err := reg.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Process.Kill(); _ = reg.Wait() })
	for deadline := time.Now().Add(15 * time.Second); ; {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/readyz", regPort)) //nolint:gosec,noctx
		if err == nil {
			resp.Body.Close() //nolint:errcheck,gosec
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("registry not ready")
		}
		time.Sleep(100 * time.Millisecond)
	}

	env := append(os.Environ(), "MOCKLY_CACHE_DIR="+cache,
		fmt.Sprintf("MOCKLY_REGISTRY_TOKEN_LOCALHOST___%d=tc-e2e-token", regPort))
	src := filepath.Join(dir, "src")
	writeTestFile(t, filepath.Join(src, "pack.yaml"), "description: testcontainers e2e pack\n")
	writeTestFile(t, filepath.Join(src, "mockly.yaml"), `protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: hello
        request: {method: GET, path: /hello}
        response: {status: 200, body: from-pack}
`)
	ref := host + "/acme/hello:^1.0.0"
	project := filepath.Join(dir, "project")
	writeTestFile(t, filepath.Join(project, "mockly.yaml"), "packs:\n  - ref: '"+ref+"'\n")
	for _, args := range [][]string{
		{"publish", src, "-t", host + "/acme/hello:1.0.0"},
		{"fetch", "-c", filepath.Join(project, "mockly.yaml")},
	} {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mockly %s: %v\n%s", args[0], err, out)
		}
	}
	// The container runs as UID 65532 and --frozen-lockfile writes private
	// copies into the cache.
	_ = filepath.WalkDir(cache, func(p string, d fs.DirEntry, _ error) error {
		if d != nil && d.IsDir() {
			return os.Chmod(p, 0o777)
		}
		return os.Chmod(p, 0o666)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	opts := []Option{
		WithPacks(ref),
		WithLockFile(filepath.Join(project, "mockly.lock")),
		WithCacheDir(cache),
		WithFrozenLockfile(),
		WithOffline(),
		WithExposedPorts("8080/tcp"),
	}
	if img := os.Getenv("MOCKLY_TEST_IMAGE"); img != "" {
		opts = append(opts, WithImage(img))
	}
	c, err := Run(ctx, opts...)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })

	h, err := c.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p, err := c.MappedPort(ctx, "8080/tcp")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(fmt.Sprintf("http://%s:%s/hello", h, p.Port())) //nolint:gosec,noctx
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "from-pack" {
		t.Errorf("pack mock: %d %q", resp.StatusCode, body)
	}
}
