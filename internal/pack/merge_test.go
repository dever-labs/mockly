package pack_test

import (
	"os"
	"path/filepath"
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
	res, err := pack.MergePacks(local, []pack.PackConfig{a, b})
	if err != nil {
		t.Fatal(err)
	}
	warnings := res.Warnings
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
	// Another port than the local server: the pack runs a server of its own.
	mustMerge(t, local, p)
	if len(local.PackServers) != 1 || local.PackServers[0].Protocols.Redis.Port != 6380 || local.Protocols.Redis.Port != 6379 {
		t.Fatalf("pack servers = %+v, redis = %+v", local.PackServers, local.Protocols.Redis)
	}
	// The same port: a redis server serves one source only.
	local = cfgYAML(t, "protocols:\n  redis:\n    enabled: true\n    port: 6379\n")
	p = packCfg(t, "a", "protocols:\n  redis:\n    enabled: true\n    port: 6380\n", func(s *pack.Spec) { s.PortOffset = -1 })
	wantMergeError(t, local, []pack.PackConfig{p}, "redis conflict on port 6379", "one source only", "port_offset")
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
	) + "  websocket:\n    enabled: true\n    port: 7981\n    mocks:\n      - id: ws\n        path: /ws\n      - id: ws-root\n        path: /\n" +
		"  coap:\n    enabled: true\n    port: 5583\n    mocks:\n      - {id: c, method: GET, path: /temp, response: {code: \"2.05\"}}\n"
	ftp := "  ftp:\n    enabled: true\n    port: 2021\n    passive_port_start: 30000\n    files: []\n"
	// A prefix that would only confine part of the pack is refused...
	wantMergeError(t, cfgYAML(t, httpCfg("8080")), []pack.PackConfig{packCfg(t, "a", y+ftp, func(s *pack.Spec) { s.PathPrefix = "/pay" })},
		"path_prefix", "ftp", "port_offset")
	// ... while port_offset moves all of it, FTP's passive range included.
	off := cfgYAML(t, httpCfg("8080"))
	mustMerge(t, off, packCfg(t, "b", "protocols:\n"+ftp+"  redis:\n    enabled: true\n    port: 0\n", func(s *pack.Spec) { s.PortOffset = 100 }))
	if f := off.Protocols.FTP; f == nil || f.Port != 2121 || f.PassivePortStart != 30100 {
		t.Errorf("ftp = %+v, want port 2121 and passive_port_start 30100", f)
	}
	p := packCfg(t, "a", y, func(s *pack.Spec) { s.PortOffset = 100; s.PathPrefix = "/pay" })
	if _, err := pack.MergePacks(local, []pack.PackConfig{p}); err != nil {
		t.Fatal(err)
	}
	// Nothing the pack wrote is rewritten: the prefix sits next to it.
	m := mocksByID(local)
	if r := m["lit"].Request; r.Path != "/x" || r.PathPrefix != "/pay" || m["lit"].Listener != "" {
		t.Errorf("lit = %+v (want /x under /pay on the default 8080 listener)", r)
	}
	if r := m["rx"].Request; r.PathRegex != "^/r/[0-9]+$" || r.PathPrefix != "/pay" || r.Path != "" {
		t.Errorf("rx = %+v, want the regex as written, under /pay", r)
	}
	if r := m["l"].Request; r.PathPrefix != "" || r.Path != "/x" {
		t.Errorf("the local mock was changed: %+v", r)
	}
	ws := local.Protocols.WebSocket
	if ws == nil || ws.Port != 8081 || ws.Mocks[0].Path != "/pay/ws" || ws.Mocks[1].Path != "/pay" {
		t.Errorf("websocket = %+v", ws)
	}
	if c := local.Protocols.CoAP; c == nil || c.Port != 5683 || c.Mocks[0].Path != "/temp" || c.Mocks[0].PathPrefix != "/pay" {
		t.Errorf("coap = %+v", c)
	}
}

// TestMergePortOffsetOverflow: an offset that pushes a port past 65535 is an
// error saying which port, not a bind failure at startup.
func TestMergePortOffsetOverflow(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml string
		off  int
		want []string
	}{
		"default port":   {httpCfg("65000"), 600, []string{"http server", "65000", "65600"}},
		"http listener":  {"protocols:\n  http:\n    enabled: true\n    port: 8080\n    listeners:\n      - {name: admin, port: 65500}\n    mocks: []\n", 100, []string{`http listener "admin"`, "65500", "65600"}},
		"other protocol": {"protocols:\n  redis:\n    enabled: true\n    port: 65530\n", 6, []string{"redis server", "65530", "65536"}},
		"ftp passive":    {"protocols:\n  ftp:\n    enabled: true\n    port: 2121\n    passive_port_start: 65000\n    files: []\n", 600, []string{"passive_port_start", "65000", "65600"}},
		"below 1":        {httpCfg("80"), -80, []string{"http server", "from port 80 to 0"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := packCfg(t, "a", tc.yaml, func(s *pack.Spec) { s.PortOffset = tc.off })
			wantMergeError(t, cfgYAML(t, ""), []pack.PackConfig{p}, append(tc.want, "team/a:1.0.0", "port_offset")...)
		})
	}
	// Up to the last port is fine, and a disabled protocol is not shifted
	// into an error.
	p := packCfg(t, "a", httpCfg("65000")+"  redis:\n    enabled: false\n    port: 65530\n", func(s *pack.Spec) { s.PortOffset = 535 })
	local := cfgYAML(t, "")
	mustMerge(t, local, p)
	if local.Protocols.HTTP.Port != 65535 {
		t.Fatalf("http port = %d", local.Protocols.HTTP.Port)
	}
}

func TestMergeLocalDisabledProtocolStaysDisabled(t *testing.T) {
	local := cfgYAML(t, "protocols:\n  http:\n    enabled: false\n    port: 8080\n")
	p := packCfg(t, "a", httpCfg("8080", httpMock("p", "/p", "p")))
	res, err := pack.MergePacks(local, []pack.PackConfig{p})
	if err != nil {
		t.Fatal(err)
	}
	warnings := res.Warnings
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
	res, err := pack.MergePacks(local, []pack.PackConfig{a, b})
	if err != nil {
		t.Fatal(err)
	}
	warnings := res.Warnings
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

func TestCheckConflictsSingleServerProtocolOnTwoPorts(t *testing.T) {
	local := pack.Footprint{"redis": {{Port: 6379}}}
	err := pack.CheckConflicts(local, []pack.PackFootprint{{Ref: "p", Footprint: pack.Footprint{"redis": {{Port: 6380}}}}})
	if err != nil {
		t.Fatalf("redis on another port (the pack's own server): %v", err)
	}
	// HTTP on another port is fine: it becomes a named listener.
	if err := pack.CheckConflicts(pack.Footprint{"http": {{Port: 8080}}},
		[]pack.PackFootprint{{Ref: "p", Footprint: pack.Footprint{"http": {{Port: 9000}}}}}); err != nil {
		t.Fatalf("http on two ports: %v", err)
	}
}

// TestParseSpecsValidatesRemaps: path_prefix is literal path segments only —
// never something the matcher (or a router) would read as a pattern — and
// port_offset stays within the port range.
func TestParseSpecsValidatesRemaps(t *testing.T) {
	specs, err := pack.ParseSpecs([]config.PackSpec{{Ref: "team/a", PathPrefix: "/pay/v2", PortOffset: 100}})
	if err != nil || specs[0].PathPrefix != "/pay/v2" || specs[0].PortOffset != 100 {
		t.Fatalf("specs = %+v err = %v", specs, err)
	}
	for _, prefix := range []string{"pay", "/pay/", "/", "/*", "/{t}", "/pay/..", "/./pay", "/a b", "/pay?x", "//pay", "/re:x"} {
		_, err := pack.ParseSpecs([]config.PackSpec{{Ref: "team/a", PathPrefix: prefix}})
		if err == nil || !strings.Contains(err.Error(), "path_prefix") || !strings.Contains(err.Error(), "team/a") || !strings.Contains(err.Error(), "literal path segments") {
			t.Errorf("path_prefix %q: err = %v, want it rejected, naming the pack and the rule", prefix, err)
		}
	}
	for _, off := range []int{-1, 65535, 70000} {
		_, err := pack.ParseSpecs([]config.PackSpec{{Ref: "team/a", PortOffset: off}})
		if err == nil || !strings.Contains(err.Error(), "port_offset") || !strings.Contains(err.Error(), "between 0 and 65534") {
			t.Errorf("port_offset %d: err = %v, want it rejected with the range", off, err)
		}
	}
	if _, err := pack.ParseSpecs([]config.PackSpec{{Ref: "team/a", PortOffset: 65534}}); err != nil {
		t.Errorf("port_offset 65534: %v", err)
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
		// A WebSocket mock without a path is registered as a route when the
		// server starts, which panics.
		"websocket mock without a path": {"protocols:\n  websocket:\n    enabled: true\n    port: 8081\n    mocks:\n      - {id: chat}\n", `must start with "/"`},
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
