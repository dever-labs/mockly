package main

import (
	"bytes"
	"context"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

// TestYankDeprecateRemoveCommands drives the three commands against a real
// registry: what they print, and what the registry then serves.
func TestYankDeprecateRemoveCommands(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	t.Setenv("MOCKLY_SESSIONS_FILE", filepath.Join(t.TempDir(), "sessions.json"))
	t.Setenv("YANK_TEST_PUBLISHER", "publisher-secret")
	t.Setenv("YANK_TEST_ADMIN", "admin-secret")
	srv, err := registry.New(registry.Config{Storage: t.TempDir(), Tokens: []registry.TokenConfig{
		{Name: "publisher", Env: "YANK_TEST_PUBLISHER", Publish: []string{"team"}},
		{Name: "operator", Env: "YANK_TEST_ADMIN", Publish: []string{"*"}, Admin: true},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	u, _ := url.Parse(ts.URL)
	host := u.Host
	t.Setenv(pack.TokenEnvVar(host), "publisher-secret")
	for _, tag := range []string{"1.0.0", "1.1.0"} {
		if out, err := runCmd(t, publishCmd(), "", writePackSource(t), "-t", host+"/team/api:"+tag); err != nil {
			t.Fatalf("publish %s: %v\n%s", tag, err, out)
		}
	}
	index := func() *pack.Index {
		t.Helper()
		ix, err := pack.NewClient().FetchIndex(context.Background(), mustParseRef(t, host+"/team/api"))
		if err != nil {
			t.Fatal(err)
		}
		return ix
	}

	ref := host + "/team/api:1.1.0"
	if out, err := runCmd(t, yankCmd(), "", ref, "--reason", "broken"); err != nil || !strings.Contains(out, ref+" is now yanked") {
		t.Fatalf("yank: %v\n%s", err, out)
	}
	if out, err := runCmd(t, yankCmd(), "", ref, "--reason", "broken"); err != nil || !strings.Contains(out, "nothing to do") {
		t.Errorf("yank again: %v\n%s", err, out)
	}
	if ix := index(); ix.Latest != "1.0.0" || !ix.Find("1.1.0").Yanked {
		t.Errorf("after yank: %+v", ix)
	}
	if out, err := runCmd(t, yankCmd(), "", ref, "--undo"); err != nil || !strings.Contains(out, "is no longer yanked") {
		t.Errorf("unyank: %v\n%s", err, out)
	}
	if _, err := runCmd(t, yankCmd(), "", host+"/team/api:^1.0.0"); err == nil {
		t.Error("yank of a range was accepted")
	}

	if out, err := runCmd(t, deprecateCmd(), "", host+"/team/api", "--message", "use team/api2"); err != nil || !strings.Contains(out, "is now deprecated") {
		t.Fatalf("deprecate: %v\n%s", err, out)
	}
	if ix := index(); ix.Deprecated == nil || ix.Deprecated.Message != "use team/api2" {
		t.Errorf("after deprecate: %+v", ix.Deprecated)
	}
	if _, err := runCmd(t, deprecateCmd(), "", host+"/team/api"); err == nil {
		t.Error("deprecate without --message or --undo was accepted")
	}
	if out, err := runCmd(t, deprecateCmd(), "", host+"/team/api", "--undo"); err != nil || !strings.Contains(out, "is no longer deprecated") {
		t.Errorf("undeprecate: %v\n%s", err, out)
	}

	// Removing takes an admin token, and a reason.
	if _, err := runCmd(t, registryRemoveCmd(), "", ref); err == nil || !strings.Contains(err.Error(), "--reason is required") {
		t.Errorf("remove without --reason: %v", err)
	}
	if _, err := runCmd(t, registryRemoveCmd(), "", ref, "--reason", "leak"); err == nil || !strings.Contains(err.Error(), "not an admin token") {
		t.Errorf("remove with a publish token: %v", err)
	}
	t.Setenv(pack.TokenEnvVar(host), "admin-secret")
	if out, err := runCmd(t, registryRemoveCmd(), "", ref, "--reason", "leak"); err != nil || !strings.Contains(out, ref+" was removed") {
		t.Fatalf("remove: %v\n%s", err, out)
	}
	if v := index().Find("1.1.0"); v == nil || !v.Removed {
		t.Errorf("after remove: %+v", v)
	}
}

func mustParseRef(t *testing.T, s string) pack.Reference {
	t.Helper()
	r, err := pack.ParseReference(s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestStartDenyYankedNeedsTheNetwork: --deny-yanked reads each pack's
// index.json, which --offline never fetches, so the two are refused
// together rather than the check being skipped without a word.
func TestStartDenyYankedNeedsTheNetwork(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "mockly.yaml")
	if err := os.WriteFile(cfg, []byte("mockly:\n  api:\n    port: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if code := run([]string{"start", "-c", cfg, "--offline", "--deny-yanked"}, &stderr); code == 0 || !strings.Contains(stderr.String(), "can't be combined with --offline") {
		t.Fatalf("start --offline --deny-yanked: exit %d\n%s", code, stderr.String())
	}
}
