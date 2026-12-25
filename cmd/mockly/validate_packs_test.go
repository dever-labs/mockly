package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestConfigValidateMergesPacks is the regression test for `mockly config
// validate` ignoring packs: — it reported a config as valid that `mockly
// start` then refused. It validates the effective config, offline.
func TestConfigValidateMergesPacks(t *testing.T) {
	f := newPackFixture(t, testHTTP("8080", "mine GET /mine")+"packs:\n  - ref: HOST/team/api:1.0.0\n    path_prefix: /api\n")
	f.publish("team/api:1.0.0", "/x")
	validate := func() (string, error) {
		var err error
		stdout, _ := captureOutput(t, func() { err = f.run(configValidateCmd, f.cfgPath) })
		return stdout, err
	}

	// Not fetched yet: it cannot be validated, and nothing is downloaded or
	// locked to find out.
	_, err := validate()
	if err == nil || !strings.Contains(err.Error(), "cannot validate") || !strings.Contains(err.Error(), "team/api") || !strings.Contains(err.Error(), "mockly fetch") {
		t.Fatalf("unfetched pack: err = %v, want \"cannot validate ... run mockly fetch\"", err)
	}
	if n := f.requests.Load(); n != 0 {
		t.Fatalf("validate made %d registry request(s)", n)
	}
	if _, err := os.Stat(f.lockPath); !os.IsNotExist(err) {
		t.Fatalf("validate wrote mockly.lock (stat err = %v)", err)
	}

	f.mustRun(fetchCmd)
	lock := readFile(t, f.lockPath)
	f.requests.Store(0)
	stdout, err := validate()
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	if !strings.Contains(stdout, "valid") || !strings.Contains(stdout, "with pack "+f.host+"/team/api:1.0.0: 1 http mock (path_prefix /api)") {
		t.Fatalf("stdout = %q, want the config reported valid with its pack", stdout)
	}

	// What start refuses, validate refuses: here, the pack's path on a
	// local path once the prefix is gone.
	writeTestFile(t, f.cfgPath, testHTTP("8080", "mine GET /x")+"packs:\n  - ref: "+f.host+"/team/api:1.0.0\n")
	if _, err := validate(); err == nil || !strings.Contains(err.Error(), "http conflict on port 8080") {
		t.Fatalf("conflicting pack: err = %v, want the conflict start reports", err)
	}

	// Locked but no longer cached.
	wipeCache(t)
	if _, err := validate(); err == nil || !strings.Contains(err.Error(), "cannot validate") || !strings.Contains(err.Error(), "is not in the local cache") {
		t.Fatalf("uncached pack: err = %v", err)
	}
	if n := f.requests.Load(); n != 0 {
		t.Fatalf("validate made %d registry request(s)", n)
	}
	if got := readFile(t, f.lockPath); got != lock {
		t.Fatalf("validate rewrote mockly.lock:\n%s", got)
	}
}

// TestApplySendsOnlyTheFilesOwnMocksAndSaysSo: `mockly apply` does not apply
// packs (a running instance gets them from `mockly start`); it must say so
// instead of looking as if it had.
func TestApplySendsOnlyTheFilesOwnMocksAndSaysSo(t *testing.T) {
	var mu sync.Mutex
	var posted []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var m struct{ ID string }
		_ = json.Unmarshal(body, &m)
		mu.Lock()
		posted = append(posted, r.URL.Path+" "+m.ID)
		mu.Unlock()
	}))
	defer api.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(api.URL, "http://"))
	if _, err := strconv.Atoi(port); err != nil {
		t.Fatal(err)
	}

	f := newPackFixture(t, "mockly:\n  api:\n    port: "+port+"\n"+testHTTP("8080", "mine GET /mine")+"packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publish("team/api:1.0.0", "/x")
	var err error
	_, stderr := captureOutput(t, func() {
		cmd := applyCmd()
		cmd.SetArgs([]string{"-f", f.cfgPath})
		cmd.SetOut(&bytes.Buffer{})
		err = cmd.Execute()
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(posted) != 1 || posted[0] != "/api/mocks/http mine" {
		t.Fatalf("posted = %v, want only the file's own mock", posted)
	}
	if !strings.Contains(stderr, "declares 1 pack(s)") || !strings.Contains(stderr, "only the file's own HTTP mocks") {
		t.Fatalf("stderr = %q, want a note that packs are not applied", stderr)
	}
	if n := f.requests.Load(); n != 0 {
		t.Fatalf("apply made %d registry request(s)", n)
	}
}

// TestStartPrintsWhatEachPackContributed: the per-pack summary `mockly start`
// prints with its banner — ref, resolved version, mocks by protocol, remaps.
func TestStartPrintsWhatEachPackContributed(t *testing.T) {
	f := newPackFixture(t, testHTTP("8080", "pay GET /pay")+"packs:\n  - ref: HOST/team/payments:^1.0.0\n  - ref: HOST/team/users:1.0.0\n    path_prefix: /users\n    port_offset: 100\n")
	f.publishConfig("team/payments:1.2.0", testHTTP("8080", "pay GET /pay", "refund POST /refund"))
	f.publishConfig("team/users:1.0.0", testHTTP("8080", "list GET /", "get GET /{id}"))

	var proj *packProject
	_, stderr := captureOutput(t, func() {
		var err error
		if proj, err = loadEffectiveProject(t.Context(), f.cfgPath, pack.InstallOptions{}); err != nil {
			t.Fatal(err)
		}
	})
	var out bytes.Buffer
	printPackSummary(&out, proj.merged)
	want := "→ Pack              " + f.host + "/team/payments:1.2.0: 1 http mock, 1 overridden\n" +
		"→ Pack              " + f.host + "/team/users:1.0.0: 2 http mocks (path_prefix /users, port_offset 100)\n"
	if out.String() != want {
		t.Fatalf("summary:\n%s\nwant:\n%s", out.String(), want)
	}
	if strings.Count(stderr, "\n") != 1 || !strings.Contains(stderr, `"pay" from local config overrides`) {
		t.Fatalf("stderr = %q, want exactly one line for the one override", stderr)
	}

	// No packs, no lines.
	out.Reset()
	printPackSummary(&out, nil)
	if out.Len() != 0 {
		t.Fatalf("summary without packs = %q", out.String())
	}
}
