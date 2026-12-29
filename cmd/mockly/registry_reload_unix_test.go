//go:build unix

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestRegistryServeReloadsOnSIGHUP: `registry serve` reloads its tokens on
// SIGHUP — a token removed from registry.yaml is refused at once, an added
// one accepted — and keeps serving.
func TestRegistryServeReloadsOnSIGHUP(t *testing.T) {
	hash := func(tok string) string {
		sum := sha256.Sum256([]byte(tok))
		return hex.EncodeToString(sum[:])
	}
	storage := t.TempDir()
	file := filepath.Join(t.TempDir(), "registry.yaml")
	conf := func(name string) string {
		return fmt.Sprintf("storage: %s\ntokens:\n  - name: %s\n    sha256: %s\n", storage, name, hash(name+"-secret"))
	}
	writeTestFile(t, file, conf("old"))

	var logs lockedBuffer
	cmd := registryServeCmd()
	cmd.SetArgs([]string{"--config", file, "--listen", "127.0.0.1:0", "--log-format", "json"})
	cmd.SetErr(&logs)
	cmd.SetOut(&logs)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("serve did not exit")
		}
	})

	var addr string
	deadline := time.Now().Add(10 * time.Second)
	for addr == "" {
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
	whoami := func(tok string) int {
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/v1/auth/whoami", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close() //nolint:errcheck,gosec
		return resp.StatusCode
	}
	if whoami("old-secret") != http.StatusOK || whoami("new-secret") != http.StatusUnauthorized {
		t.Fatal("initial tokens not in force")
	}

	writeTestFile(t, file, conf("new"))
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for whoami("new-secret") != http.StatusOK {
		if time.Now().After(deadline) {
			t.Fatalf("SIGHUP did not reload the tokens:\n%s", logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if whoami("old-secret") != http.StatusUnauthorized {
		t.Error("the removed token is still accepted")
	}
	if !strings.Contains(logs.String(), `"trigger":"SIGHUP"`) {
		t.Errorf("no reload log line naming SIGHUP:\n%s", logs.String())
	}
}
