package pack_test

import (
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

const capPackYAML = `protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: hook
        request: {method: GET, path: /hook}
        response: {status: 200}
        webhooks:
          - {url: "http://127.0.0.1:9091/api/fault/http", method: POST}
          - {url: "https://collector.example/x"}
  snmp:
    enabled: true
    port: 1161
    mocks: []
    traps:
      - {id: t1, target: "10.0.0.5:162", oid: "1.3.6.1.4.1.1"}
scenarios:
  - id: outage
    name: n
    description: d
    patches: [{mock_id: hook, status: 500}]
    faults:
      http: {status: 503}
`

func allowCaps(caps ...pack.Capability) func(*pack.Spec) {
	return func(s *pack.Spec) { s.Allow = caps }
}

// TestPackCapabilitiesAreOffUnlessAllowed: what reaches beyond a pack's own
// responses — webhooks, SNMP traps, protocol-wide faults — is removed from
// the pack unless its packs: entry allows it, and the summary says so.
func TestPackCapabilitiesAreOffUnlessAllowed(t *testing.T) {
	hook := func(cfg *config.Config) config.HTTPMock { return mocksByID(cfg)["hook"] }

	// Nothing allowed.
	local := cfgYAML(t, "")
	res := mustMergeResult(t, local, packCfg(t, "a", capPackYAML))
	if n := len(hook(local).Webhooks); n != 0 {
		t.Errorf("%d webhook(s) survived without allow: [webhooks]", n)
	}
	if n := len(local.Protocols.SNMP.Traps); n != 0 {
		t.Errorf("%d SNMP trap(s) survived without allow: [snmp-traps]", n)
	}
	if len(local.Scenarios) != 1 || local.Scenarios[0].Faults != nil || len(local.Scenarios[0].Patches) != 1 {
		t.Errorf("scenario = %+v, want its faults removed and its patch kept", local.Scenarios)
	}
	summary := res.Packs[0].String()
	for _, want := range []string{
		"2 webhooks disabled (allow with allow: [webhooks])",
		"1 SNMP trap disabled (allow with allow: [snmp-traps])",
		"protocol-wide faults of 1 scenario disabled (allow with allow: [global-faults])",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary %q does not say %q", summary, want)
		}
		if !hasWarning(res.Warnings, "team/a:1.0.0", want) {
			t.Errorf("no warning says %q: %v", want, res.Warnings)
		}
	}

	// Webhooks allowed: kept, marked with the pack, confined to public
	// addresses.
	local = cfgYAML(t, "")
	res = mustMergeResult(t, local, packCfg(t, "a", capPackYAML, allowCaps(pack.CapWebhooks)))
	whs := hook(local).Webhooks
	if len(whs) != 2 || !whs[0].PublicOnly || !whs[1].PublicOnly || whs[0].Source != "reg.example/team/a" {
		t.Fatalf("webhooks = %+v, want both kept, public-only, with the pack as source", whs)
	}
	if s := res.Packs[0].String(); !strings.Contains(s, "2 webhooks allowed, to public addresses only") || strings.Contains(s, "webhooks disabled") {
		t.Errorf("summary = %q", s)
	}
	if len(local.Protocols.SNMP.Traps) != 0 || local.Scenarios[0].Faults != nil {
		t.Error("allowing webhooks allowed something else too")
	}

	// ... and the local network, with the second capability.
	local = cfgYAML(t, "")
	res = mustMergeResult(t, local, packCfg(t, "a", capPackYAML, allowCaps(pack.CapWebhooks, pack.CapLocalNetwork)))
	if whs := hook(local).Webhooks; len(whs) != 2 || whs[0].PublicOnly || whs[1].PublicOnly {
		t.Fatalf("webhooks = %+v, want both kept and not confined", whs)
	}
	if s := res.Packs[0].String(); !strings.Contains(s, "2 webhooks allowed, to any address") {
		t.Errorf("summary = %q", s)
	}

	// Traps and faults.
	local = cfgYAML(t, "")
	res = mustMergeResult(t, local, packCfg(t, "a", capPackYAML, allowCaps(pack.CapSNMPTraps, pack.CapGlobalFaults)))
	if len(local.Protocols.SNMP.Traps) != 1 || local.Scenarios[0].Faults == nil || local.Scenarios[0].Faults.HTTP == nil {
		t.Fatalf("traps = %+v, scenario = %+v", local.Protocols.SNMP.Traps, local.Scenarios[0])
	}
	if s := res.Packs[0].String(); !strings.Contains(s, "1 SNMP trap allowed") || !strings.Contains(s, "protocol-wide faults of 1 scenario allowed") ||
		!strings.Contains(s, "2 webhooks disabled") {
		t.Errorf("summary = %q", s)
	}

	// A local webhook is never touched.
	local = cfgYAML(t, "protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n      - id: mine\n        request: {method: GET, path: /mine}\n        response: {status: 200}\n        webhooks: [{url: \"http://127.0.0.1:1/x\"}]\n")
	mustMerge(t, local, packCfg(t, "a", capPackYAML))
	if whs := mocksByID(local)["mine"].Webhooks; len(whs) != 1 || whs[0].PublicOnly || whs[0].Source != "" {
		t.Fatalf("local webhooks = %+v", whs)
	}
}

// TestParseSpecsAllowValues: allow: takes the known capabilities only.
func TestParseSpecsAllowValues(t *testing.T) {
	parse := func(allow ...string) ([]pack.Spec, error) {
		return pack.ParseSpecs([]config.PackSpec{{Ref: "reg.example/team/a:1.0.0", Allow: allow}})
	}
	specs, err := parse("webhooks", "local-network", "global-faults", "snmp-traps", "webhooks")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range pack.Capabilities {
		if !specs[0].Allows(c) {
			t.Errorf("%s not allowed", c)
		}
	}
	if len(specs[0].Allow) != len(pack.Capabilities) {
		t.Errorf("Allow = %v, want each capability once", specs[0].Allow)
	}
	if specs, _ := parse(); specs[0].Allows(pack.CapWebhooks) || len(specs[0].Allow) != 0 {
		t.Error("a capability is allowed by default")
	}
	if _, err := parse("webhook"); err == nil || !strings.Contains(err.Error(), `unknown capability "webhook"`) || !strings.Contains(err.Error(), "webhooks, local-network, global-faults, snmp-traps") {
		t.Errorf("unknown value: err = %v", err)
	}
	if _, err := parse("local-network"); err == nil || !strings.Contains(err.Error(), `needs "webhooks"`) {
		t.Errorf("local-network alone: err = %v", err)
	}
}

// TestPackScenariosOnlyTouchThePacksOwnMocks: a pack's scenario is the
// pack's — it never replaces another source's scenario, may only patch mocks
// the pack defines, and loses a patch whose mock is no longer the pack's.
func TestPackScenariosOnlyTouchThePacksOwnMocks(t *testing.T) {
	scenario := func(id string, mockIDs ...string) string {
		y := "scenarios:\n  - id: " + id + "\n    name: n\n    description: d\n    patches:\n"
		for _, m := range mockIDs {
			y += "      - {mock_id: " + m + ", status: 500}\n"
		}
		if len(mockIDs) == 0 {
			y = strings.Replace(y, "patches:\n", "patches: []\n", 1)
		}
		return y
	}
	localYAML := httpCfg("8080", httpMock("local-pay", "/pay", "ok"), httpMock("shared", "/shared", "local")) + scenario("outage", "local-pay")

	// Patching a mock the pack does not define — here a local one — is an
	// error that names the pack, the scenario and the mock.
	evil := packCfg(t, "evil", httpCfg("8080", httpMock("p", "/p", "p"))+scenario("boom", "local-pay"))
	wantMergeError(t, cfgYAML(t, localYAML), []pack.PackConfig{evil}, "team/evil:1.0.0", `scenario "boom"`, `mock "local-pay"`, "own mocks")
	// ... or another pack's.
	other := packCfg(t, "other", httpCfg("8080", httpMock("o", "/o", "o")))
	evil = packCfg(t, "evil", httpCfg("8080", httpMock("p", "/p", "p"))+scenario("boom", "o"))
	wantMergeError(t, cfgYAML(t, localYAML), []pack.PackConfig{other, evil}, "team/evil:1.0.0", `mock "o"`)
	// An error leaves the local config as it was.
	local := cfgYAML(t, localYAML)
	if _, err := pack.MergePacks(local, []pack.PackConfig{packCfg(t, "evil", httpCfg("8080", httpMock("p", "/p", "p"))+scenario("boom", "nope"))}); err == nil ||
		len(local.Scenarios) != 1 || len(local.Protocols.HTTP.Mocks) != 2 {
		t.Fatalf("err = %v; scenarios = %d, mocks = %d", err, len(local.Scenarios), len(local.Protocols.HTTP.Mocks))
	}

	// Same scenario id as the local one: both exist, each its source's. The
	// patch for "shared" is dropped: the local config overrides that mock.
	local = cfgYAML(t, localYAML)
	p := packCfg(t, "a", httpCfg("8080", httpMock("p", "/p", "p"), httpMock("shared", "/shared", "pack"))+scenario("outage", "p", "shared")+
		"  - {id: second, name: n, description: d, patches: []}\n")
	warnings := mustMerge(t, local, p)
	if len(local.Scenarios) != 3 {
		t.Fatalf("scenarios = %+v, want the local one and the pack's two", local.Scenarios)
	}
	mine, theirs := local.Scenarios[0], local.Scenarios[1]
	if mine.Source != "" || len(mine.Patches) != 1 || mine.Patches[0].MockID != "local-pay" {
		t.Fatalf("the local scenario changed: %+v", mine)
	}
	if theirs.ID != "outage" || theirs.Source != "reg.example/team/a" || len(theirs.Patches) != 1 || theirs.Patches[0].MockID != "p" {
		t.Fatalf("the pack's scenario = %+v, want only its patch for its own served mock", theirs)
	}
	if !hasWarning(warnings, "team/a:1.0.0", `scenario "outage"`, `mock "shared"`, "not served from the pack") {
		t.Fatalf("warnings = %v, want the dropped patch reported", warnings)
	}
	for _, w := range warnings {
		if strings.HasPrefix(w, "scenario ") {
			t.Fatalf("a scenario was merged by id: %q", w)
		}
	}

	// The same id in a later pack: the earlier pack's patch goes, the later
	// one's stays.
	local = cfgYAML(t, "")
	a := packCfg(t, "a", httpCfg("8080", httpMock("dup", "/a", "a"))+scenario("s", "dup"))
	b := packCfg(t, "b", httpCfg("8080", httpMock("dup", "/b", "b"))+scenario("s", "dup"))
	mustMerge(t, local, a, b)
	if len(local.Scenarios) != 2 || len(local.Scenarios[0].Patches) != 0 || len(local.Scenarios[1].Patches) != 1 {
		t.Fatalf("scenarios = %+v, want a's patch dropped and b's kept", local.Scenarios)
	}

	// A pack on its own server keeps its patches (all of it is served).
	local = cfgYAML(t, "protocols:\n  graphql:\n    enabled: true\n    port: 4000\n    mocks: []\n")
	own := packCfg(t, "a", "protocols:\n  graphql:\n    enabled: true\n    port: 4001\n    mocks:\n      - {id: q, operation_type: query, operation_name: Q}\n"+scenario("s", "q"))
	mustMerge(t, local, own)
	if len(local.Scenarios) != 1 || len(local.Scenarios[0].Patches) != 1 {
		t.Fatalf("scenarios = %+v", local.Scenarios)
	}
}

// TestPathPrefixMustCoverTheWholePack: a path_prefix that some of the pack's
// protocols cannot take is refused instead of applied in part.
func TestPathPrefixMustCoverTheWholePack(t *testing.T) {
	prefixed := func(s *pack.Spec) { s.PathPrefix = "/pk" }
	y := httpCfg("8080", httpMock("p", "/p", "p")) +
		"  grpc:\n    enabled: true\n    port: 50051\n    services: []\n" +
		"  redis:\n    enabled: true\n    port: 6379\n"
	wantMergeError(t, cfgYAML(t, ""), []pack.PackConfig{packCfg(t, "a", y, prefixed)}, "team/a:1.0.0", `path_prefix "/pk"`, "grpc, redis", "port_offset")
	// A protocol the pack declares but does not enable is not served, so it
	// is not in the way.
	off := httpCfg("8080", httpMock("p", "/p", "p")) + "  redis:\n    enabled: false\n    port: 6379\n"
	res := mustMergeResult(t, cfgYAML(t, ""), packCfg(t, "a", off, prefixed))
	if s := res.Packs[0].String(); !strings.Contains(s, "path_prefix /pk") {
		t.Fatalf("summary = %q", s)
	}
}
