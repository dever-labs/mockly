//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// lockedBuffer is a bytes.Buffer the server's goroutines can write while the
// test reads.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestRegistryServeEndToEnd runs the real `registry serve` command: flags
// plus a config file, JSON logs, a publish and a fetch through the CLI's own
// client, then SIGTERM — which must drain and return nil (exit 0).
func TestRegistryServeEndToEnd(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	t.Setenv("MOCKLY_SESSIONS_FILE", filepath.Join(t.TempDir(), "sessions.json"))
	t.Setenv("SERVE_TEST_TOKEN", "serve-test-secret")
	storage := t.TempDir()
	file := filepath.Join(t.TempDir(), "registry.yaml")
	writeTestFile(t, file, "listen: \"127.0.0.1:1\"\nstorage: "+storage+"\nshutdown_grace: 5s\n")

	var logs lockedBuffer
	cmd := registryServeCmd()
	cmd.SetArgs([]string{"--config", file, "--listen", "127.0.0.1:0", "--token-env", "SERVE_TEST_TOKEN", "--log-format", "json"})
	cmd.SetErr(&logs)
	cmd.SetOut(&logs)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(context.Background()) }()

	// The listening line carries the address the flag (not the file) chose.
	var addr string
	deadline := time.Now().Add(10 * time.Second)
	for addr == "" {
		select {
		case err := <-done:
			t.Fatalf("serve exited early: %v\n%s", err, logs.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve never started listening:\n%s", logs.String())
		}
		for _, line := range strings.Split(logs.String(), "\n") {
			var entry map[string]any
			if json.Unmarshal([]byte(line), &entry) == nil && entry["msg"] == "registry listening" {
				addr, _ = entry["addr"].(string)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), `"env":"SERVE_TEST_TOKEN"`) || !strings.Contains(logs.String(), "named after the variable") {
		t.Errorf("the log doesn't say how the --token-env token is named:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "serve-test-secret") {
		t.Error("the log contains the token")
	}

	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz: %v %v", resp, err)
	}
	resp.Body.Close() //nolint:errcheck,gosec

	// A second server on the same storage refuses to start.
	second := registryServeCmd()
	if out, err := runCmd(t, second, "", "--storage", storage, "--listen", "127.0.0.1:0"); err == nil || !strings.Contains(err.Error(), "in use by another registry process") {
		t.Errorf("second serve on the same storage: err = %v\n%s", err, out)
	}

	// Publish with the CLI (token via the host's env var), then fetch.
	ref := addr + "/team/api:1.0.0"
	t.Setenv(pack.TokenEnvVar(addr), "serve-test-secret")
	out, err := runCmd(t, publishCmd(), "", writePackSource(t), "-t", ref)
	if err != nil || !strings.Contains(out, "Published "+ref) {
		t.Fatalf("mockly publish: %v\n%s", err, out)
	}
	if out, err := runCmd(t, publishCmd(), "", writePackSource(t), "-t", ref); err != nil || !strings.Contains(out, "already published with identical content") {
		t.Fatalf("mockly publish again: %v\n%s", err, out)
	}
	parsed, err := pack.ParseReference(ref)
	if err != nil {
		t.Fatal(err)
	}
	in := &pack.Installer{Client: pack.NewClient()}
	if _, _, err := in.Install(context.Background(), []pack.Spec{{Ref: parsed}}, nil, pack.InstallOptions{}); err != nil {
		t.Fatalf("fetching what was published: %v", err)
	}
	if !strings.Contains(logs.String(), `"msg":"published"`) || !strings.Contains(logs.String(), `"token":"SERVE_TEST_TOKEN"`) {
		t.Errorf("no publish log line naming the token:\n%s", logs.String())
	}

	// SIGTERM: graceful, exit 0.
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve after SIGTERM: %v, want nil (exit 0)\n%s", err, logs.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("serve did not exit after SIGTERM:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), `"msg":"shutdown complete"`) {
		t.Errorf("no shutdown log line:\n%s", logs.String())
	}
}
