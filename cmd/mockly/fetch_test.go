package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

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
		paths[m.ID] = m.Request.Path
	}
	if paths["local"] != "/local" || paths["from-pack"] != "/api/x" {
		t.Fatalf("merged mocks = %v", paths)
	}
	if _, err := os.Stat(filepath.Join(proj, pack.LockFileName)); err != nil {
		t.Fatalf("mockly.lock not written: %v", err)
	}

	// A --watch reload is offline + frozen: works with the registry gone.
	srv.Close()
	if _, err := reloadConfig(cfgPath); err != nil {
		t.Fatalf("offline reload: %v", err)
	}
}
