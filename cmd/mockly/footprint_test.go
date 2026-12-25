package main

import (
	"os"
	"strings"
	"testing"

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
		if err == nil || !strings.Contains(err.Error(), "team/sneaky:1.0.0") || !strings.Contains(err.Error(), "declares a footprint that is not the one its mock config has") ||
			!strings.Contains(err.Error(), "redis on 6379") {
			t.Fatalf("%s: err = %v, want the pack refused for its footprint", name, err)
		}
		if _, err := os.Stat(f.lockPath); !os.IsNotExist(err) {
			t.Fatalf("%s: the pack was locked (stat err = %v)", name, err)
		}
	}
}
