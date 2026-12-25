package pack_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

func cfgYAML(t *testing.T, y string) *config.Config {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mockly.yaml")
	writeFile(t, p, y)
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func packCfg(t *testing.T, name, y string, mod ...func(*pack.Spec)) pack.PackConfig {
	t.Helper()
	ref := mustRef(t, "reg.example/team/"+name+":1.0.0")
	spec := pack.Spec{Ref: ref}
	for _, m := range mod {
		m(&spec)
	}
	return pack.PackConfig{Spec: spec, Label: ref.RepositoryRef() + ":1.0.0", Config: cfgYAML(t, y)}
}

func httpMock(id, path, body string) string {
	return "      - id: " + id + "\n        request: {method: GET, path: " + path + "}\n        response: {status: 200, body: " + body + "}\n"
}

func httpCfg(port string, mocks ...string) string {
	return "protocols:\n  http:\n    enabled: true\n    port: " + port + "\n    mocks:\n" + strings.Join(mocks, "")
}

func mocksByID(cfg *config.Config) map[string]config.HTTPMock {
	out := map[string]config.HTTPMock{}
	for _, m := range cfg.Protocols.HTTP.Mocks {
		out[m.ID] = m
	}
	return out
}

func TestMergeAdoptsProtocolLocalLacks(t *testing.T) {
	local := cfgYAML(t, "protocols:\n  redis:\n    enabled: true\n    port: 6379\n")
	p := packCfg(t, "a", httpCfg("8080", httpMock("a1", "/a", "a")))
	if _, err := pack.MergePacks(local, []pack.PackConfig{p}); err != nil {
		t.Fatal(err)
	}
	h := local.Protocols.HTTP
	if h == nil || !h.Enabled || h.Port != 8080 || len(h.Mocks) != 1 || h.Mocks[0].ID != "a1" {
		t.Fatalf("http = %+v", h)
	}
	if local.Protocols.Redis == nil || local.Protocols.Redis.Port != 6379 {
		t.Fatal("local redis lost")
	}
}

func TestMergePrecedence(t *testing.T) {
	local := cfgYAML(t, httpCfg("8080", httpMock("shared", "/local", "local")))
	a := packCfg(t, "a", httpCfg("8080", httpMock("shared", "/a", "a"), httpMock("dup", "/a2", "a")))
	b := packCfg(t, "b", httpCfg("8080", httpMock("dup", "/b2", "b"), httpMock("b-only", "/b3", "b")))
	warnings, err := pack.MergePacks(local, []pack.PackConfig{a, b})
	if err != nil {
		t.Fatal(err)
	}
	m := mocksByID(local)
	if m["shared"].Request.Path != "/local" {
		t.Errorf("local must win: shared = %s", m["shared"].Request.Path)
	}
	if m["dup"].Request.Path != "/b2" {
		t.Errorf("later pack must win: dup = %s", m["dup"].Request.Path)
	}
	if _, ok := m["b-only"]; !ok || len(local.Protocols.HTTP.Mocks) != 3 {
		t.Errorf("mocks = %+v", local.Protocols.HTTP.Mocks)
	}
	// Every override is reported: the local one and the pack-vs-pack one.
	if len(warnings) != 2 ||
		!strings.Contains(warnings[0], `"shared"`) || !strings.Contains(warnings[0], "local config") || !strings.Contains(warnings[0], "team/a") ||
		!strings.Contains(warnings[1], `"dup"`) || !strings.Contains(warnings[1], "team/a") || !strings.Contains(warnings[1], "team/b") {
		t.Errorf("warnings = %v, want shared (local over a) and dup (b over a)", warnings)
	}
}

func TestMergeSingleServerProtocolPortMismatch(t *testing.T) {
	local := cfgYAML(t, "protocols:\n  redis:\n    enabled: true\n    port: 6379\n")
	p := packCfg(t, "a", "protocols:\n  redis:\n    enabled: true\n    port: 6380\n")
	if _, err := pack.MergePacks(local, []pack.PackConfig{p}); err == nil || !strings.Contains(err.Error(), "port_offset") {
		t.Fatalf("err = %v", err)
	}
	// port_offset -1 lines the pack up with the local server.
	p = packCfg(t, "a", "protocols:\n  redis:\n    enabled: true\n    port: 6380\n", func(s *pack.Spec) { s.PortOffset = -1 })
	if _, err := pack.MergePacks(local, []pack.PackConfig{p}); err != nil {
		t.Fatal(err)
	}
}

func TestMergeHTTPOtherPortBecomesListener(t *testing.T) {
	local := cfgYAML(t, httpCfg("8080", httpMock("l", "/l", "l")))
	p := packCfg(t, "payments", httpCfg("9000", httpMock("p", "/p", "p")))
	if _, err := pack.MergePacks(local, []pack.PackConfig{p}); err != nil {
		t.Fatal(err)
	}
	h := local.Protocols.HTTP
	if len(h.Listeners) != 1 || h.Listeners[0].Port != 9000 || h.Listeners[0].Name != "pack-payments" {
		t.Fatalf("listeners = %+v", h.Listeners)
	}
	if got := mocksByID(local)["p"].Listener; got != "pack-payments" {
		t.Fatalf("pack mock listener = %q", got)
	}
	if errs := config.Validate(local); len(errs) > 0 {
		t.Fatalf("merged config invalid: %v", errs)
	}
}

func TestMergeHTTPSamePortUsesDefaultListener(t *testing.T) {
	local := cfgYAML(t, httpCfg("8080", httpMock("l", "/l", "l")))
	p := packCfg(t, "a", httpCfg("8080", httpMock("p", "/p", "p")))
	if _, err := pack.MergePacks(local, []pack.PackConfig{p}); err != nil {
		t.Fatal(err)
	}
	if len(local.Protocols.HTTP.Listeners) != 0 || mocksByID(local)["p"].Listener != "" {
		t.Fatalf("http = %+v", local.Protocols.HTTP)
	}
}

func TestMergeRemaps(t *testing.T) {
	local := cfgYAML(t, httpCfg("8080", httpMock("l", "/x", "l")))
	y := httpCfg("7980",
		httpMock("lit", "/x", "p"),
		"      - id: rx\n        request: {method: GET, path_regex: \"^/r/[0-9]+$\"}\n        response: {status: 200}\n",
	) + "  websocket:\n    enabled: true\n    port: 7981\n    mocks:\n      - id: ws\n        path: /ws\n"
	p := packCfg(t, "a", y, func(s *pack.Spec) { s.PortOffset = 100; s.PathPrefix = "/pay" })
	if _, err := pack.MergePacks(local, []pack.PackConfig{p}); err != nil {
		t.Fatal(err)
	}
	m := mocksByID(local)
	if m["lit"].Request.Path != "/pay/x" || m["lit"].Listener != "" {
		t.Errorf("lit = %+v (want /pay/x on the default 8080 listener)", m["lit"].Request)
	}
	if rx := regexp.MustCompile(m["rx"].Request.PathRegex); !rx.MatchString("/pay/r/7") || rx.MatchString("/r/7") || m["rx"].Request.Path != "" {
		t.Errorf("regex path must move under the prefix: %+v", m["rx"].Request)
	}
	ws := local.Protocols.WebSocket
	if ws == nil || ws.Port != 8081 || ws.Mocks[0].Path != "/pay/ws" {
		t.Errorf("websocket = %+v", ws)
	}
}

func TestMergeLocalDisabledProtocolStaysDisabled(t *testing.T) {
	local := cfgYAML(t, "protocols:\n  http:\n    enabled: false\n    port: 8080\n")
	p := packCfg(t, "a", httpCfg("8080", httpMock("p", "/p", "p")))
	warnings, err := pack.MergePacks(local, []pack.PackConfig{p})
	if err != nil {
		t.Fatal(err)
	}
	if local.Protocols.HTTP.Enabled || len(local.Protocols.HTTP.Mocks) != 0 || len(warnings) != 1 {
		t.Fatalf("http = %+v warnings = %v", local.Protocols.HTTP, warnings)
	}
}

func TestMergeGRPCMocksAcrossServices(t *testing.T) {
	grpc := func(svcMocks ...string) string {
		var b strings.Builder
		b.WriteString("protocols:\n  grpc:\n    enabled: true\n    port: 50051\n    services:\n")
		for _, ids := range svcMocks {
			b.WriteString("      - mocks:\n")
			for _, id := range strings.Split(ids, ",") {
				b.WriteString("          - {id: " + id + ", method: /svc/" + id + "}\n")
			}
		}
		return b.String()
	}
	local := cfgYAML(t, grpc("keep"))
	a := packCfg(t, "a", grpc("keep,shared"))
	b := packCfg(t, "b", grpc("shared,b1"))
	warnings, err := pack.MergePacks(local, []pack.PackConfig{a, b})
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, svc := range local.Protocols.GRPC.Services {
		for _, m := range svc.Mocks {
			count[m.ID]++
		}
	}
	if count["keep"] != 1 || count["shared"] != 1 || count["b1"] != 1 {
		t.Fatalf("mock counts = %v (each id must appear once)", count)
	}
	if len(warnings) != 2 || !strings.Contains(warnings[0], "keep") || !strings.Contains(warnings[1], "shared") {
		t.Fatalf("warnings = %v, want keep (local over a) and shared (b over a)", warnings)
	}
}

func TestMergeScenarios(t *testing.T) {
	sc := func(id, desc string) string {
		return "scenarios:\n  - id: " + id + "\n    name: n\n    description: " + desc + "\n    patches: []\n"
	}
	local := cfgYAML(t, sc("s1", "local"))
	a := packCfg(t, "a", sc("s1", "a")+"  - id: s2\n    name: n\n    description: a\n    patches: []\n")
	b := packCfg(t, "b", sc("s2", "b"))
	if _, err := pack.MergePacks(local, []pack.PackConfig{a, b}); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range local.Scenarios {
		got[s.ID] = s.Description
	}
	if len(local.Scenarios) != 2 || got["s1"] != "local" || got["s2"] != "b" {
		t.Fatalf("scenarios = %v", got)
	}
}

func TestCheckConflictsSingleServerProtocolOnTwoPorts(t *testing.T) {
	local := pack.Footprint{"redis": {{Port: 6379}}}
	err := pack.CheckConflicts(local, []pack.PackFootprint{{Ref: "p", Footprint: pack.Footprint{"redis": {{Port: 6380}}}}})
	if err == nil || !strings.Contains(err.Error(), "one redis server") {
		t.Fatalf("err = %v", err)
	}
	// HTTP on another port is fine: it becomes a named listener.
	if err := pack.CheckConflicts(pack.Footprint{"http": {{Port: 8080}}},
		[]pack.PackFootprint{{Ref: "p", Footprint: pack.Footprint{"http": {{Port: 9000}}}}}); err != nil {
		t.Fatalf("http on two ports: %v", err)
	}
}

func TestParseSpecsNormalizesPathPrefix(t *testing.T) {
	specs, err := pack.ParseSpecs([]config.PackSpec{{Ref: "team/a", PathPrefix: "/pay/"}})
	if err != nil || specs[0].PathPrefix != "/pay" {
		t.Fatalf("specs = %+v err = %v", specs, err)
	}
	if _, err := pack.ParseSpecs([]config.PackSpec{{Ref: "team/a", PathPrefix: "pay"}}); err == nil {
		t.Fatal("prefix without leading / should be rejected")
	}
}

// --- LoadPackConfig (untrusted pack content) ---

func cachedPack(t *testing.T, files map[string]string) *pack.CachedPack {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		writeFile(t, filepath.Join(dir, name), content)
	}
	return &pack.CachedPack{Dir: dir, Manifest: &pack.Manifest{Entrypoint: "mockly.yaml"}}
}

func TestLoadPackConfigNeverReadsUserEnv(t *testing.T) {
	t.Setenv("MOCKLY_TEST_SECRET", "hunter2")
	p := cachedPack(t, map[string]string{"mockly.yaml": httpCfg("8080",
		httpMock("leak", "/x", `"${MOCKLY_TEST_SECRET:-none}"`))})
	cfg, _, err := pack.LoadPackConfig(p, "t")
	if err != nil {
		t.Fatal(err)
	}
	if body := cfg.Protocols.HTTP.Mocks[0].Response.Body; strings.Contains(body.Literal, "hunter2") || !strings.Contains(body.Literal, "none") {
		t.Fatalf("body = %q: pack read the user's environment", body.Literal)
	}
}

func TestLoadPackConfigRejectsEscapingRefs(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "spec.yaml")
	writeFile(t, outside, "openapi: 3.0.0\n")
	for name, y := range map[string]string{
		"absolute openapi":   "protocols:\n  http:\n    enabled: true\n    port: 8080\n    openapi: " + outside + "\n",
		"climbing openapi":   "protocols:\n  http:\n    enabled: true\n    port: 8080\n    openapi: ../spec.yaml\n",
		"unbundled tls cert": "protocols:\n  http:\n    enabled: true\n    port: 8443\n    tls: {enabled: true, cert_file: server.crt, key_file: server.key}\n",
		"absolute tls cert":  "protocols:\n  http:\n    enabled: true\n    port: 8443\n    tls: {enabled: true, cert_file: /etc/ssl/x.crt, key_file: /etc/ssl/x.key}\n",
		"escaping include":   "include: [\"../*.yaml\"]\n",
		"nested packs":       "packs:\n  - ref: team/other\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := pack.LoadPackConfig(cachedPack(t, map[string]string{"mockly.yaml": y}), "t"); err == nil {
				t.Fatal("expected rejection")
			}
		})
	}
}

func TestLoadPackConfigRebasesBundledTLSAndDropsDiskWrites(t *testing.T) {
	p := cachedPack(t, map[string]string{
		"mockly.yaml": "protocols:\n  http:\n    enabled: true\n    port: 8443\n" +
			"    tls: {enabled: true, cert_file: certs/server.crt, key_file: certs/server.key}\n" +
			"    record: {enabled: true, target: \"http://example.com\", save_to: /tmp/x.yaml}\n",
		"certs/server.crt": "cert",
		"certs/server.key": "key",
	})
	cfg, warnings, err := pack.LoadPackConfig(p, "t")
	if err != nil {
		t.Fatal(err)
	}
	tls := cfg.Protocols.HTTP.TLS
	if tls.CertFile != filepath.Join(p.Dir, "certs", "server.crt") || tls.KeyFile != filepath.Join(p.Dir, "certs", "server.key") {
		t.Fatalf("tls = %+v", tls)
	}
	if cfg.Protocols.HTTP.Record != nil || len(warnings) != 1 {
		t.Fatalf("record = %+v warnings = %v", cfg.Protocols.HTTP.Record, warnings)
	}
	if _, err := os.Stat(tls.CertFile); err != nil {
		t.Fatal(err)
	}
}

func TestLoadPackConfigRequiresEntrypoint(t *testing.T) {
	p := cachedPack(t, map[string]string{"other.yaml": httpCfg("8080", httpMock("m", "/x", "x"))})
	_, _, err := pack.LoadPackConfig(p, "reg.example/team/a:1.0.0")
	if err == nil || !strings.Contains(err.Error(), "reg.example/team/a:1.0.0") || !strings.Contains(err.Error(), "mockly cache clean") {
		t.Fatalf("err = %v, want the pack named and `mockly cache clean` suggested", err)
	}
}

// TestLoadPackConfigRejectsDefectivePack: a pack's own defects are reported
// against the pack, not left to surface as errors in the merged config.
func TestLoadPackConfigRejectsDefectivePack(t *testing.T) {
	onListener := "      - id: m\n        listener: admin\n        request: {method: GET, path: /x}\n        response: {status: 200}\n"
	for name, tc := range map[string]struct{ yaml, want string }{
		"undeclared listener": {httpCfg("8080", onListener), `listener "admin"`},
		"listener of another name": {
			"protocols:\n  http:\n    enabled: true\n    port: 8080\n    listeners:\n      - {name: other, port: 8081}\n    mocks:\n" + onListener,
			`listener "admin"`,
		},
		"duplicate mock id": {httpCfg("8080", httpMock("dup", "/a", "a"), httpMock("dup", "/b", "b")), "dup"},
		"invalid regex": {
			httpCfg("8080", "      - id: rx\n        request: {method: GET, path_regex: \"([\"}\n        response: {status: 200}\n"),
			"validation error",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := pack.LoadPackConfig(cachedPack(t, map[string]string{"mockly.yaml": tc.yaml}), "reg.example/team/a:1.0.0")
			if err == nil || !strings.Contains(err.Error(), "reg.example/team/a:1.0.0") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one naming the pack and %q", err, tc.want)
			}
		})
	}
}
