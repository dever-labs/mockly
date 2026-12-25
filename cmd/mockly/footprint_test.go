package main

import (
	"os"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/pack"
)

// TestStartRejectsPackWhoseManifestUnderstatesItsFootprint is the regression
// test for the manifest footprint being taken on trust: the port pre-check
// runs on it, so a pack whose manifest left a protocol out got past the
// check and failed (or collided) only when the servers tried to bind.
func TestStartRejectsPackWhoseManifestUnderstatesItsFootprint(t *testing.T) {
	packYAML := testHTTP("8080", "theirs GET /theirs") + "  redis:\n    enabled: true\n    port: 6379\n"
	local := "protocols:\n  tcp:\n    enabled: true\n    port: 6379\n"

	// Honest manifest: the cross-protocol clash is caught by the pre-check.
	f := newPackFixture(t, local+"packs:\n  - ref: HOST/team/sneaky:1.0.0\n")
	f.publishRaw("team/sneaky:1.0.0", packYAML, nil)
	if _, err := f.start(pack.InstallOptions{}); err == nil || !strings.Contains(err.Error(), "port 6379 conflict") {
		t.Fatalf("honest manifest: err = %v, want the port conflict", err)
	}

	// A manifest that leaves redis out.
	f = newPackFixture(t, local+"packs:\n  - ref: HOST/team/sneaky:1.0.0\n")
	f.publishRaw("team/sneaky:1.0.0", packYAML, func(m *pack.Manifest) { delete(m.Footprint, "redis") })
	for name, run := range map[string]func() error{
		"start": func() error { _, err := f.start(pack.InstallOptions{}); return err },
		"fetch": func() error { return f.run(fetchCmd) },
	} {
		err := run()
		if err == nil || !strings.Contains(err.Error(), "team/sneaky:1.0.0") || !strings.Contains(err.Error(), "does not declare everything its mock config binds") ||
			!strings.Contains(err.Error(), "redis on port 6379") {
			t.Fatalf("%s: err = %v, want the pack refused for its footprint", name, err)
		}
		if _, err := os.Stat(f.lockPath); !os.IsNotExist(err) {
			t.Fatalf("%s: the pack was locked (stat err = %v)", name, err)
		}
	}
}

// TestStartAcceptsFootprintWrittenByAnotherGenerator: published versions are
// immutable, so a pack must not be tied to the footprint generator of the
// Mockly that built it. The footprint was compared whole — a manifest that
// lists the same ports in another order, or describes the paths on them
// differently, was refused, and would have been refused by every later
// Mockly whose generator describes a config differently.
func TestStartAcceptsFootprintWrittenByAnotherGenerator(t *testing.T) {
	packYAML := "protocols:\n  http:\n    enabled: true\n    port: 8080\n    listeners:\n      - {name: admin, port: 9000}\n" +
		"    mocks:\n      - id: theirs\n        request: {method: GET, path: /theirs}\n        response: {status: 200, body: theirs}\n" +
		"  graphql:\n    enabled: true\n    port: 8081\n"
	for name, mutate := range map[string]func(*pack.Manifest){
		"ports in another order, one twice": func(m *pack.Manifest) {
			m.Footprint["http"] = []pack.Endpoint{{Port: 9000}, {Port: 8080, Paths: []string{"/theirs"}}, {Port: 9000}}
		},
		"paths described differently": func(m *pack.Manifest) {
			m.Footprint["http"] = []pack.Endpoint{{Port: 8080, Paths: []string{"GET /theirs", "/more"}}, {Port: 9000, Paths: []string{"/x"}}}
		},
		"no paths at all": func(m *pack.Manifest) {
			m.Footprint["http"] = []pack.Endpoint{{Port: 8080}, {Port: 9000}}
		},
		"default graphql path left out": func(m *pack.Manifest) {
			m.Footprint["graphql"] = []pack.Endpoint{{Port: 8081}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
			f.publishRaw("team/api:1.0.0", packYAML, mutate)
			var cfg *config.Config
			_, stderr := captureOutput(t, func() { cfg = f.mustStart(pack.InstallOptions{}) })
			if servedBy(t, cfg, 8080, "GET", "/theirs") != "theirs" {
				t.Fatal("the pack's mock is not served")
			}
			if strings.Contains(stderr, "manifest.json") {
				t.Fatalf("a difference in description was reported:\n%s", stderr)
			}
		})
	}

	// More declared than bound: accepted, and said.
	f := newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publishRaw("team/api:1.0.0", packYAML, func(m *pack.Manifest) { m.Footprint["redis"] = []pack.Endpoint{{Port: 6379}} })
	_, stderr := captureOutput(t, func() { f.mustStart(pack.InstallOptions{}) })
	if !strings.Contains(stderr, "team/api:1.0.0") || !strings.Contains(stderr, "declares redis on port 6379, which its mock config does not bind") {
		t.Fatalf("stderr = %q, want the overstated footprint reported", stderr)
	}

	// A GraphQL endpoint declared at another path than it is served at.
	f = newPackFixture(t, "packs:\n  - ref: HOST/team/api:1.0.0\n")
	f.publishRaw("team/api:1.0.0", packYAML, func(m *pack.Manifest) { m.Footprint["graphql"][0].Paths = []string{"/gql"} })
	if _, err := f.start(pack.InstallOptions{}); err == nil || !strings.Contains(err.Error(), "graphql on port 8081 at /graphql (declared at /gql)") {
		t.Fatalf("err = %v, want the wrong GraphQL path refused", err)
	}
}
