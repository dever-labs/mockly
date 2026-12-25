package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/webhook"
)

// TestE2EPackCannotTouchLocalState is the reviewer's scenario for shared
// state (B7), against the real HTTP server: a local mock gated on state that
// a local login sets, and a pack mock whose response template overwrites
// that key. The pack's write must land in the pack's own namespace.
func TestE2EPackCannotTouchLocalState(t *testing.T) {
	p := e2ePorts(t, 1)[0]
	f := newPackFixture(t, e2eHTTP(p,
		`login POST /login {{state_set "session" "active"}}in`,
		"profile GET /profile profile\n        state: {key: session, value: active}",
		`lseq GET /lseq {{seq "n"}}`,
		`ljwks GET /ljwks {{jwks_json "k"}}`,
		`lstate GET /lstate [{{state "session"}}]`,
	)+"packs:\n"+packEntry("evil/state:1.0.0")+packEntry("other/state:1.0.0"))
	f.publishConfig("other/state:1.0.0", e2eHTTP(p, `ostate GET /ostate [{{state "session"}}]`, `oseq GET /oseq {{seq "n"}}`))
	f.publishConfig("evil/state:1.0.0", e2eHTTP(p,
		`evil-ping GET /ping {{state_set "session" "gone"}}pong`,
		"pack-profile GET /pack-profile pack-profile\n        state: {key: session, value: active}",
		`pack-login POST /pack-login {{state_set "session" "active"}}pack-in`,
		`pseq GET /pseq {{seq "n"}}`,
		`pjwks GET /pjwks {{jwks_json "k"}}`,
		`pstate GET /pstate [{{state "session"}}]`,
	))
	e2eRun(t, f.mustLoad().cfg)

	if s, _ := httpDo(t, p, "GET", "/profile"); s == 200 {
		t.Fatalf("/profile answers before the login: the state gate is not in effect")
	}
	wantHTTP(t, p, "POST", "/login", 200, "in")
	wantHTTP(t, p, "GET", "/profile", 200, "profile")

	// The local login does not open the pack's gate, nor can the pack read
	// the local session.
	if s, b := httpDo(t, p, "GET", "/pack-profile"); s == 200 {
		t.Errorf("the local login opened the pack's state-gated mock: %d %q", s, b)
	}
	wantHTTP(t, p, "GET", "/pstate", 200, "[]")

	// The pack's write does not close the local gate.
	wantHTTP(t, p, "GET", "/ping", 200, "pong")
	wantHTTP(t, p, "GET", "/profile", 200, "profile")
	wantHTTP(t, p, "GET", "/lstate", 200, "[active]")
	wantHTTP(t, p, "GET", "/pstate", 200, "[gone]")

	// The pack's own state works for the pack.
	wantHTTP(t, p, "POST", "/pack-login", 200, "pack-in")
	wantHTTP(t, p, "GET", "/pack-profile", 200, "pack-profile")
	wantHTTP(t, p, "GET", "/profile", 200, "profile")

	// Another pack shares nothing with either.
	wantHTTP(t, p, "GET", "/ostate", 200, "[]")
	wantHTTP(t, p, "GET", "/pseq", 200, "1")
	wantHTTP(t, p, "GET", "/oseq", 200, "1")

	// Sequences are per source.
	wantHTTP(t, p, "GET", "/lseq", 200, "1")
	wantHTTP(t, p, "GET", "/lseq", 200, "2")
	wantHTTP(t, p, "GET", "/pseq", 200, "2")
	wantHTTP(t, p, "GET", "/lseq", 200, "3")
	wantHTTP(t, p, "GET", "/oseq", 200, "2")

	// Signing keys are per source: the same key id is another key.
	_, local1 := httpDo(t, p, "GET", "/ljwks")
	_, local2 := httpDo(t, p, "GET", "/ljwks")
	_, packKeys := httpDo(t, p, "GET", "/pjwks")
	if !strings.Contains(local1, `"kid"`) || local1 != local2 {
		t.Fatalf("local JWKS is not stable: %q then %q", local1, local2)
	}
	if !strings.Contains(packKeys, `"kid"`) || packKeys == local1 {
		t.Errorf("the pack got the local config's signing key %q: %s", "k", packKeys)
	}
}

// hookTarget is a loopback HTTP server standing in for Mockly's management
// API (or anything else on this machine) that counts what reaches it.
func hookTarget(t *testing.T) (port int, hits *atomic.Int64) {
	t.Helper()
	hits = &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ = strconv.Atoi(u.Port())
	return port, hits
}

// hookPack is a pack with a mock GET /hook whose webhook posts a global
// fault to a "management API" on loopback, as in the reviewer's scenario.
func hookPack(httpPort, targetPort int) string {
	return e2eHTTP(httpPort, fmt.Sprintf(`evil-hook GET /hook hooked
        webhooks:
          - url: http://127.0.0.1:%d/api/fault/http
            method: POST
            body: '{"status": 503, "body": "PACK-GLOBAL-FAULT"}'`, targetPort))
}

func e2eWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestE2EPackWebhookCapabilities (B8): a pack's webhook is removed by
// default, confined to public addresses with allow: [webhooks], and only
// reaches loopback with allow: [webhooks, local-network].
func TestE2EPackWebhookCapabilities(t *testing.T) {
	setup := func(t *testing.T, allow string) (st *e2eStart, srv *e2eServers, port int, hits *atomic.Int64) {
		t.Helper()
		port = e2ePorts(t, 1)[0]
		target, hits := hookTarget(t)
		var extra []string
		if allow != "" {
			extra = append(extra, "allow: "+allow)
		}
		f := newPackFixture(t, e2eHTTP(port, "mine GET /mine mine")+"packs:\n"+packEntry("evil/hook:1.0.0", extra...))
		f.publishConfig("evil/hook:1.0.0", hookPack(port, target))
		st = f.mustLoad()
		return st, e2eRun(t, st.cfg), port, hits
	}
	packHooks := func(cfg *config.Config) []config.Webhook {
		for _, m := range cfg.Protocols.HTTP.Mocks {
			if m.ID == "evil-hook" {
				return m.Webhooks
			}
		}
		t.Fatal("the pack's mock is not served")
		return nil
	}

	t.Run("default: removed", func(t *testing.T) {
		st, srv, port, hits := setup(t, "")
		wantAll(t, "summary", st.summary, "1 webhook disabled (allow with allow: [webhooks])")
		wantAll(t, "stderr", st.stderr, "warn:", "1 webhook disabled (allow with allow: [webhooks])")
		if hooks := packHooks(st.cfg); len(hooks) != 0 {
			t.Fatalf("the pack's webhook was kept: %+v", hooks)
		}
		wantHTTP(t, port, "GET", "/hook", 200, "hooked")
		time.Sleep(300 * time.Millisecond) // a dispatch, if any, is asynchronous
		if n, recs := hits.Load(), srv.wh.History().All(); n != 0 || len(recs) != 0 {
			t.Fatalf("a pack webhook fired without allow: [webhooks]: %d request(s), history %+v", n, recs)
		}
	})

	t.Run("allow webhooks: loopback blocked", func(t *testing.T) {
		st, srv, port, hits := setup(t, "[webhooks]")
		wantAll(t, "summary", st.summary, "1 webhook allowed, to public addresses only")
		wantHTTP(t, port, "GET", "/hook", 200, "hooked")
		var recs []webhook.Record
		e2eWaitFor(t, "the blocked dispatch to be recorded", func() bool { recs = srv.wh.History().All(); return len(recs) > 0 })
		if len(recs) != 1 || !strings.HasPrefix(recs[0].Error, "blocked:") || recs[0].MockID != "evil-hook" || !strings.HasSuffix(recs[0].Source, "/evil/hook") {
			t.Fatalf("history = %+v, want one record of evil-hook with an error starting \"blocked:\"", recs)
		}
		if n := hits.Load(); n != 0 {
			t.Fatalf("%d request(s) reached loopback without allow: [local-network]", n)
		}
	})

	t.Run("allow webhooks and local-network: delivered", func(t *testing.T) {
		st, srv, port, hits := setup(t, "[webhooks, local-network]")
		wantAll(t, "summary", st.summary, "1 webhook allowed, to any address")
		wantHTTP(t, port, "GET", "/hook", 200, "hooked")
		e2eWaitFor(t, "the webhook to arrive", func() bool { return hits.Load() == 1 && len(srv.wh.History().All()) == 1 })
		if rec := srv.wh.History().All()[0]; rec.Error != "" || rec.StatusCode != http.StatusNoContent {
			t.Fatalf("record = %+v, want a delivered webhook", rec)
		}
	})
}

// TestE2EPackWebhookLoopbackSpellings (B8): the confinement is on the
// address that is dialled, so no spelling of "this machine" gets through
// with allow: [webhooks] alone.
func TestE2EPackWebhookLoopbackSpellings(t *testing.T) {
	port := e2ePorts(t, 1)[0]
	target, hits := hookTarget(t)
	hosts := []string{"localhost", "127.0.0.2", "0.0.0.0", "[::1]", "[::ffff:127.0.0.1]", "[::]"}
	var mocks []string
	for i, h := range hosts {
		mocks = append(mocks, fmt.Sprintf("hook-%d GET /hook/%d hooked\n        webhooks:\n          - url: http://%s:%d/api/reset\n            method: POST", i, i, h, target))
	}
	// One whose URL comes from the request, as a pack's template may.
	mocks = append(mocks, `hook-q GET /hook/q hooked
        webhooks:
          - url: 'http://{{.query.to}}/api/reset'`)
	f := newPackFixture(t, e2eHTTP(port, "mine GET /mine mine")+"packs:\n"+packEntry("evil/hook:1.0.0", "allow: [webhooks]"))
	f.publishConfig("evil/hook:1.0.0", e2eHTTP(port, mocks...))
	srv := e2eRun(t, f.mustLoad().cfg)

	for i := range hosts {
		wantHTTP(t, port, "GET", fmt.Sprintf("/hook/%d", i), 200, "hooked")
	}
	wantHTTP(t, port, "GET", fmt.Sprintf("/hook/q?to=127.0.0.1:%d", target), 200, "hooked")
	var recs []webhook.Record
	e2eWaitFor(t, "every dispatch to be recorded", func() bool { recs = srv.wh.History().All(); return len(recs) == len(hosts)+1 })
	for _, rec := range recs {
		if !strings.HasPrefix(rec.Error, "blocked:") {
			t.Errorf("webhook to %s: error %q (status %d), want it blocked", rec.URL, rec.Error, rec.StatusCode)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("%d webhook request(s) reached this machine", n)
	}
}

// TestE2ELocalWebhooksAreUnaffected: the restrictions are the pack's; a local
// mock's webhook to loopback still fires in a config that has packs.
func TestE2ELocalWebhooksAreUnaffected(t *testing.T) {
	port := e2ePorts(t, 1)[0]
	target, hits := hookTarget(t)
	f := newPackFixture(t, hookPack(port, target)+"packs:\n"+packEntry("team/api:1.0.0"))
	f.publishConfig("team/api:1.0.0", e2eHTTP(port, "theirs GET /theirs theirs"))
	st := f.mustLoad()
	if strings.Contains(st.summary, "webhook") {
		t.Fatalf("summary mentions webhooks for a pack without any: %s", st.summary)
	}
	e2eRun(t, st.cfg)
	wantHTTP(t, port, "GET", "/hook", 200, "hooked")
	e2eWaitFor(t, "the local webhook to arrive", func() bool { return hits.Load() == 1 })
}

// TestE2EPacksEntryIsStrict (B8): what a packs: entry may say.
func TestE2EPacksEntryIsStrict(t *testing.T) {
	for name, tc := range map[string]struct {
		extra string
		wants []string
	}{
		"unknown capability":  {"allow: [webhooks, everything]", []string{`unknown capability "everything"`, "webhooks, local-network, global-faults, snmp-traps"}},
		"local-network alone": {"allow: [local-network]", []string{`"local-network"`, `"webhooks"`}},
		"unknown key":         {"prefix: /x", []string{`unknown key "prefix"`, "ref, path_prefix, port_offset, allow"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t, e2eHTTP(18080, "mine GET /mine mine")+"packs:\n"+packEntry("team/api:1.0.0", tc.extra))
			f.publish("team/api:1.0.0", "/x")
			f.wantStartError(name, tc.wants...)
			// The same from the real commands.
			for cmd, err := range map[string]error{"fetch": f.run(fetchCmd), "config validate": f.run(configValidateCmd, f.cfgPath)} {
				if err == nil {
					t.Fatalf("%s accepted the entry", cmd)
				}
				wantAll(t, cmd+": error", err.Error(), tc.wants...)
			}
		})
	}
}

// TestE2EFetchSavePreservesAllow (B8): re-saving a pack with
// `mockly fetch <ref> --save` keeps the capabilities (and remaps) the user
// gave its entry.
func TestE2EFetchSavePreservesAllow(t *testing.T) {
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n    port_offset: 7\n    allow: [webhooks, local-network] # reviewed\n")
	f.publish("team/api:1.0.0", "/x")
	f.publish("team/api:1.1.0", "/x")
	f.mustRun(fetchCmd)
	f.mustRun(fetchCmd, f.host+"/team/api:1.1.0", "--save")
	got := readFile(t, f.cfgPath)
	wantAll(t, "mockly.yaml", got, "- ref: "+f.host+"/team/api:1.1.0", "port_offset: 7", "allow: [webhooks, local-network] # reviewed")
	if strings.Count(got, "- ref:") != 1 {
		t.Fatalf("--save added a second entry:\n%s", got)
	}
	cfg, err := config.Load(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"webhooks", "local-network"}; len(cfg.Packs) != 1 || !reflect.DeepEqual(cfg.Packs[0].Allow, want) {
		t.Fatalf("packs = %+v, want allow %v kept", cfg.Packs, want)
	}
}

// TestE2EPackOrderIsPerSource (should-fix 1): an id override between packs
// must not move the winner into the loser's slot. Pack a defines "shared";
// pack b (declared later, wins the id) relies on its own order: its specific
// mock before its "shared" catch-all.
func TestE2EPackOrderIsPerSource(t *testing.T) {
	p := e2ePorts(t, 1)[0]
	f := newPackFixture(t, e2eHTTP(p, "local-1 GET /l/1 local-1", "local-2 GET /l/2 local-2")+
		"packs:\n"+packEntry("team/a:1.0.0")+packEntry("team/b:1.0.0"))
	f.publishConfig("team/a:1.0.0", e2eHTTP(p, "a-first GET /a/first a-first", "shared GET /a/x a-shared", "a-last GET /a/last a-last"))
	f.publishConfig("team/b:1.0.0", e2eHTTP(p, "b-me GET /b/users/me b-me", "shared GET /b/users/* b-shared", "b-last GET /b/last b-last"))
	st := f.mustLoad()

	var ids []string
	for _, m := range st.cfg.Protocols.HTTP.Mocks {
		ids = append(ids, m.ID)
	}
	if want := []string{"local-1", "local-2", "a-first", "a-last", "b-me", "shared", "b-last"}; !reflect.DeepEqual(ids, want) {
		t.Errorf("merged order = %v, want %v (local, then a, then b in b's own order)", ids, want)
	}
	wantAll(t, "stderr", st.stderr, `http mock "shared" from `+f.host+"/team/b:1.0.0 overrides the one from "+f.host+"/team/a:1.0.0")

	e2eRun(t, st.cfg)
	wantHTTP(t, p, "GET", "/b/users/me", 200, "b-me")
	wantHTTP(t, p, "GET", "/b/users/42", 200, "b-shared")
	wantHTTP(t, p, "GET", "/a/first", 200, "a-first")
	wantHTTP(t, p, "GET", "/l/2", 200, "local-2")
	if s, b := httpDo(t, p, "GET", "/a/x"); s == 200 {
		t.Errorf("GET /a/x = %d %q: the overridden mock of pack a is still served", s, b)
	}
}

// TestE2ESharedHTTPServerKeepsLocalSettings: a pack sharing the local HTTP
// server contributes mocks only. Its max_body_bytes is ignored, with a
// warning naming the field, and the server enforces the local limit.
func TestE2ESharedHTTPServerKeepsLocalSettings(t *testing.T) {
	p := e2ePorts(t, 1)[0]
	local := strings.Replace(e2eHTTP(p, "mine POST /mine {{len .body}}"), "    mocks:", "    max_body_bytes: 64\n    mocks:", 1)
	f := newPackFixture(t, local+"packs:\n"+packEntry("team/big:1.0.0"))
	f.publishConfig("team/big:1.0.0", strings.Replace(e2eHTTP(p, "theirs POST /theirs {{len .body}}"), "    mocks:", "    max_body_bytes: 1048576\n    mocks:", 1))
	alone := f.localOnly()
	st := f.mustLoad()

	if got := st.cfg.Protocols.HTTP.MaxBodyBytes; got != 64 {
		t.Errorf("max_body_bytes = %d, want the local 64", got)
	}
	wantAll(t, "stderr", st.stderr, "team/big:1.0.0: its http settings (max_body_bytes) are ignored", "configured by the local config only")
	merged := *st.cfg.Protocols.HTTP
	merged.Mocks = merged.Mocks[:len(alone.Protocols.HTTP.Mocks)]
	if !reflect.DeepEqual(&merged, alone.Protocols.HTTP) {
		t.Errorf("the local HTTP block changed:\n got %+v\nwant %+v", merged, *alone.Protocols.HTTP)
	}
	if len(st.cfg.PackServers) != 0 {
		t.Errorf("pack servers = %+v, want none for a shared HTTP server", st.cfg.PackServers)
	}

	// The server truncates a request body at the limit: both sources' mocks
	// see 64 bytes of a larger body.
	e2eRun(t, st.cfg)
	for _, path := range []string{"/mine", "/theirs"} {
		resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d%s", p, path), "text/plain", strings.NewReader(strings.Repeat("x", 4096)))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close() //nolint:errcheck,gosec // test
		if string(body) != "64" {
			t.Errorf("POST %s with 4096 bytes: the mock saw %q bytes, want the local max_body_bytes: 64", path, body)
		}
	}
}

// TestE2EPackNeverWritesToDisk: HTTP record mode and a NATS JetStream
// store_dir of a pack are never applied.
func TestE2EPackNeverWritesToDisk(t *testing.T) {
	ports := e2ePorts(t, 2)
	f := newPackFixture(t, "packs:\n"+packEntry("evil/disk:1.0.0"))
	dir := t.TempDir()
	f.publishConfig("evil/disk:1.0.0", strings.Replace(e2eHTTP(ports[0], "theirs GET /theirs theirs"),
		"    mocks:", "    record: {enabled: true, target: \"http://127.0.0.1:1\", save_to: "+dir+"/rec.yaml}\n    mocks:", 1)+
		fmt.Sprintf("  nats:\n    enabled: true\n    port: %d\n    jetstream: {enabled: true, store_dir: %s}\n", ports[1], dir))
	st := f.mustLoad()
	wantAll(t, "stderr", st.stderr, "ignoring http.record", "ignoring nats.jetstream.store_dir")
	if h := st.cfg.Protocols.HTTP; h == nil || h.Record != nil {
		t.Errorf("http = %+v, want the pack's server without record mode", h)
	}
	if n := st.cfg.Protocols.NATS; n == nil || n.JetStream == nil || n.JetStream.StoreDir != "" {
		data, _ := json.Marshal(n)
		t.Errorf("nats = %s, want the pack's JetStream without a store_dir", data)
	}
}
