package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestPackCommandRequiresExactVersionTag: `mockly pack -t` with a ref that
// can't be published fails with an example of one that can, and builds
// nothing.
func TestPackCommandRequiresExactVersionTag(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "pack.yaml"), "description: d\n")
	writeTestFile(t, filepath.Join(dir, "mockly.yaml"), testHTTP("8080", "a GET /a"))
	for _, ref := range []string{"reg.example/ns/kc", "reg.example/ns/kc:^1.0.0", "reg.example/ns/kc:latest"} {
		var err error
		captureOutput(t, func() { err = execCmd(packCmd, dir, "-t", ref) })
		if err == nil || !strings.Contains(err.Error(), "exact version") || !strings.Contains(err.Error(), "reg.example/ns/kc:1.0.0") {
			t.Fatalf("-t %s: err = %v, want an exact version required, with an example", ref, err)
		}
	}
	root, err := pack.BuildsRoot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("something was built into %s (stat err = %v)", root, err)
	}
	var stdout string
	stdout, _ = captureOutput(t, func() { err = execCmd(packCmd, dir, "-t", "reg.example/ns/kc:1.0.0") })
	if err != nil || !strings.Contains(stdout, filepath.Join("kc", "1.0.0", "pack.tar.gz")) {
		t.Fatalf("exact tag: err = %v, stdout = %q", err, stdout)
	}
}

// TestPackCommandFailsLikeAConsumerWould: the CLI path of the consumer-side
// check, for the case reported from a real session — a body file that is
// not under include:.
func TestPackCommandFailsLikeAConsumerWould(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "pack.yaml"), "description: d\n")
	if err := os.Mkdir(filepath.Join(dir, "fixtures"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "fixtures", "payment.json"), "{}")
	writeTestFile(t, filepath.Join(dir, "mockly.yaml"),
		"protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n      - id: pay\n        request: {method: GET, path: /pay}\n        response: {status: 200, body: {file: ./fixtures/payment.json}}\n")
	out := filepath.Join(t.TempDir(), "p.tar.gz")
	for _, args := range [][]string{{"-o", out}, {"--dry-run"}} {
		var err error
		captureOutput(t, func() { err = execCmd(packCmd, append([]string{dir, "-t", "reg.example/team/pay:1.0.0"}, args...)...) })
		if err == nil || !strings.Contains(err.Error(), "would fail to load for consumers") || !strings.Contains(err.Error(), "fixtures/payment.json") || !strings.Contains(err.Error(), "include:") {
			t.Fatalf("%v: err = %v, want the missing body file reported as a consumer would hit it", args, err)
		}
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("a tarball was written (stat err = %v)", err)
	}
}
