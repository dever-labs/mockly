package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

// discoveryRegistry runs a real registry on loopback whose storage holds the
// given packs ("namespace/name:tag" -> description), published in order.
func discoveryRegistry(t *testing.T, packs ...[2]string) (host string) {
	t.Helper()
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	storage := t.TempDir()
	layout := pack.Layout{Root: storage}
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for i, p := range packs {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "pack.yaml"), "description: "+strconv.Quote(p[1])+"\nlicense: MIT\n")
		writeTestFile(t, filepath.Join(dir, "mockly.yaml"),
			"protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n      - id: m\n        request: {method: GET, path: /x}\n        response: {status: 200}\n")
		ref, err := pack.ParseReference("localhost/" + p[0])
		if err != nil {
			t.Fatal(err)
		}
		res, err := pack.Build(dir, ref, pack.BuildOptions{OutputPath: filepath.Join(dir, "p.tgz")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := layout.Publish(ref, []byte(readFile(t, res.TarballPath)), at.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	srv, err := registry.New(registry.Config{Storage: storage}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	hs := httptest.NewUnstartedServer(srv.Handler())
	hs.Listener.Close() //nolint:errcheck,gosec // replaced
	hs.Listener = listenUnreserved(t)
	hs.Start()
	t.Cleanup(hs.Close)
	return strings.TrimPrefix(hs.URL, "http://")
}

// runOut executes a command and returns what it wrote to its output.
func runOut(t *testing.T, c func() *cobra.Command, args ...string) (string, error) {
	t.Helper()
	cmd := c()
	var out bytes.Buffer
	cmd.SetArgs(args)
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.Execute()
	return out.String(), err
}

func TestSearchCommand(t *testing.T) {
	host := discoveryRegistry(t,
		[2]string{"payments-team/payments-api:1.0.0", "Mock of the payments API"},
		[2]string{"payments-team/payments-api:1.1.0", "Mock of the payments API"},
		[2]string{"orders-team/orders:2.0.0", "Orders \x1b[31mred\x1b[0m"},
	)

	out, err := runOut(t, searchCmd, "--registry", host, "payments")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, host+"/payments-team/payments-api") || !strings.Contains(out, "1.1.0") ||
		!strings.Contains(out, "Mock of the payments API") || strings.Contains(out, "orders") {
		t.Fatalf("search payments:\n%s", out)
	}

	// Everything, paged; registry text never reaches the terminal raw.
	out, err = runOut(t, searchCmd, "--registry", host, "--limit", "1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "orders-team/orders") || strings.Contains(out, "payments-api") ||
		!strings.Contains(out, "1-1 of 2") || strings.Contains(out, "\x1b") {
		t.Fatalf("search --limit 1:\n%q", out)
	}

	out, err = runOut(t, searchCmd, "--registry", host, "--json", "api")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Registry string              `json:"registry"`
		Results  []pack.IndexSummary `json:"results"`
		Total    int                 `json:"total"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if got.Registry != host || got.Total != 1 || got.Results[0].Name != "payments-team/payments-api" || got.Results[0].Versions != 2 {
		t.Fatalf("search --json: %+v", got)
	}

	if out, err := runOut(t, searchCmd, "--registry", host, "nothing-matches-this"); err != nil || !strings.Contains(out, "No packs found") {
		t.Fatalf("no match: %q, %v", out, err)
	}
	if _, err := runOut(t, searchCmd, "--registry", "bad host"); err == nil {
		t.Fatal("a malformed --registry was accepted")
	}
}

func TestSearchOnARegistryWithoutSearch(t *testing.T) {
	f := newPackFixture(t, "")
	_, err := runOut(t, searchCmd, "--registry", f.host, "x")
	if !errors.Is(err, pack.ErrNoSearch) {
		t.Fatalf("err = %v, want ErrNoSearch", err)
	}
}

func TestInfoCommand(t *testing.T) {
	host := discoveryRegistry(t,
		[2]string{"team/api:1.0.0", "first"},
		[2]string{"team/api:1.2.0", "third"},
		[2]string{"team/api:1.1.0", "second"},
		[2]string{"team/api:2.0.0", "major"},
	)

	out, err := runOut(t, infoCmd, host+"/team/api:^1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{host + "/team/api", "third", "^1.0.0 resolves to:", "latest:", "2.0.0", "versions (4):", "license:", "MIT", "1 http"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if !regexp.MustCompile(`(?m)^  1\.2\.0 .*← \^1\.0\.0$`).MatchString(out) {
		t.Errorf("the resolved version is not marked:\n%s", out)
	}
	// Newest version first, whatever order they were published in.
	if i, j := strings.Index(out, "  2.0.0"), strings.Index(out, "  1.0.0"); i < 0 || j < i {
		t.Errorf("versions not sorted newest first:\n%s", out)
	}

	out, err = runOut(t, infoCmd, host+"/team/api", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var got packInfo
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if got.Ref != host+"/team/api" || got.Latest != "2.0.0" || got.Resolved != "2.0.0" || got.Description != "major" ||
		len(got.Versions) != 4 || !strings.HasPrefix(got.Versions[0].Integrity, "sha256-") || got.Versions[0].PublishedAt.IsZero() {
		t.Fatalf("info --json: %+v", got)
	}

	// A range nothing satisfies still shows the versions, and fails.
	out, err = runOut(t, infoCmd, host+"/team/api:^3.0.0")
	if err == nil || !strings.Contains(out, "no published version matches") || !strings.Contains(out, "versions (4)") {
		t.Fatalf("unsatisfiable range: %v\n%s", err, out)
	}

	if _, err := runOut(t, infoCmd, host+"/team/missing"); err == nil || !strings.Contains(err.Error(), "no such pack") {
		t.Fatalf("missing pack: %v", err)
	}
}
