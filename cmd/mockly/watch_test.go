package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReloadConfig_ValidYAML_ReturnsConfig(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "mockly.yaml", `
protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: m1
        request: { method: GET, path: /m1 }
        response: { status: 200 }
`)
	cfg, err := testReload(t, path, false)
	if err != nil {
		t.Fatalf("reloadConfig: %v", err)
	}
	if cfg.Protocols.HTTP == nil || len(cfg.Protocols.HTTP.Mocks) != 1 {
		t.Fatalf("HTTP mocks = %+v, want 1", cfg.Protocols.HTTP)
	}
}

func TestReloadConfig_InvalidYAML_ReturnsError(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "mockly.yaml", "this: [is not: valid yaml")
	if _, err := testReload(t, path, false); err == nil {
		t.Fatal("expected a parse error for invalid YAML, got nil")
	}
}

func TestReloadConfig_FailsValidation_ReturnsError(t *testing.T) {
	dir := t.TempDir()
	// Two HTTP mocks sharing the same ID is a validation error.
	path := writeFile(t, dir, "mockly.yaml", `
protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: dup
        request: { method: GET, path: /a }
        response: { status: 200 }
      - id: dup
        request: { method: GET, path: /b }
        response: { status: 200 }
`)
	if _, err := testReload(t, path, false); err == nil {
		t.Fatal("expected a validation error for duplicate mock IDs, got nil")
	}
}

// TestWatchConfig_FileEdit_TriggersApplyWithNewMocks is an end-to-end test
// of the real fsnotify-based watch loop: it edits the config file on disk
// and asserts the apply callback is eventually invoked with the new mock
// set, proving the whole watch -> debounce -> reload -> validate -> apply
// pipeline works together, not just its individual pieces.
func TestWatchConfig_FileEdit_TriggersApplyWithNewMocks(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "mockly.yaml", `
protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: v1
        request: { method: GET, path: /v1 }
        response: { status: 200 }
`)

	// startWatching returns once the watcher is watching, and makes the
	// test wait, at its end, until watchConfig has returned: only then is
	// nothing of the watcher left running or printing.
	w := startWatching(t, path, false)

	if err := os.WriteFile(path, []byte(`
protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: v2
        request: { method: GET, path: /v2 }
        response: { status: 200 }
`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := w.waitApplied(1, "edit of the config")
	if mocks := cfg.Protocols.HTTP.Mocks; len(mocks) != 1 || mocks[0].ID != "v2" {
		t.Fatalf("applied mocks = %+v, want [v2]", mocks)
	}
}

func TestWatchConfig_InvalidEdit_DoesNotApply(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "mockly.yaml", `
protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: v1
        request: { method: GET, path: /v1 }
        response: { status: 200 }
`)

	w := startWatching(t, path, false)

	if err := os.WriteFile(path, []byte("this: [is not: valid yaml"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.waitOutput(&w.stderr, "error: config reload failed, keeping previous config:")
	if n := w.settled(); n != 0 {
		t.Fatalf("apply was called %d time(s) for invalid YAML, want 0", n)
	}
}

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
