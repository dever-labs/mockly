package pack_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

const unknownKeyEntrypoint = `
protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: hello
        request: { method: GET, path: /hello }
        response: { status: 200, body: hi, dealy: 5ms }
`

// A pack from the cache is loaded with a warning for a key this Mockly does
// not read (the pack may have been built by a newer one), named relative to
// the pack.
func TestLoadPackConfigWarnsAboutUnknownKeys(t *testing.T) {
	p := cachedPack(t, map[string]string{"mockly.yaml": unknownKeyEntrypoint})
	cfg, warnings, err := pack.LoadPackConfig(p, "team/p:1.0.0")
	if err != nil {
		t.Fatalf("an unknown key must not fail a cached pack's load: %v", err)
	}
	if len(cfg.Protocols.HTTP.Mocks) != 1 {
		t.Fatalf("mocks = %+v", cfg.Protocols.HTTP.Mocks)
	}
	wantStrings(t, "warnings", warnings, []string{
		`pack team/p:1.0.0: mockly.yaml:9: unknown key "protocols.http.mocks[0].response.dealy" is ignored (did you mean "delay"?)`,
	})
}

// `mockly pack` refuses the same pack: a published version can't be fixed.
func TestBuildRefusesUnknownKeys(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	dir := t.TempDir()
	for name, content := range map[string]string{"pack.yaml": "description: d\n", "mockly.yaml": unknownKeyEntrypoint} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ref, _ := pack.ParseReference("h.io/team/sample:1.0.0")
	_, err := pack.Build(dir, ref, pack.BuildOptions{DryRun: true})
	if err == nil {
		t.Fatal("Build accepted a config with an unknown key")
	}
	for _, want := range []string{"1 key(s) Mockly does not read", `mockly.yaml:9: unknown key "protocols.http.mocks[0].response.dealy"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v\nwant it to contain %q", err, want)
		}
	}
}

const enumTypoEntrypoint = `
protocols:
  dns:
    enabled: true
    port: 5353
    mocks:
      - { id: a, name: a.test, type: AAA, records: ["::1"] }
`

// A cached pack with a value its server does not implement still loads,
// with a warning: its consumer can't fix a published pack.
func TestLoadPackConfigWarnsAboutUnsupportedValues(t *testing.T) {
	p := cachedPack(t, map[string]string{"mockly.yaml": enumTypoEntrypoint})
	cfg, warnings, err := pack.LoadPackConfig(p, "team/p:1.0.0")
	if err != nil {
		t.Fatalf("an unsupported value must not fail a cached pack's load: %v", err)
	}
	if len(cfg.Protocols.DNS.Mocks) != 1 {
		t.Fatalf("mocks = %+v", cfg.Protocols.DNS.Mocks)
	}
	if len(warnings) != 1 || !strings.HasPrefix(warnings[0], "pack team/p:1.0.0: ") || !strings.Contains(warnings[0], `type "AAA" is not supported`) {
		t.Fatalf("warnings = %q, want the AAA type", warnings)
	}
}

// `mockly pack` refuses it.
func TestBuildRefusesUnsupportedValues(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	dir := t.TempDir()
	for name, content := range map[string]string{"pack.yaml": "description: d\n", "mockly.yaml": enumTypoEntrypoint} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ref, _ := pack.ParseReference("h.io/team/sample:1.0.0")
	_, err := pack.Build(dir, ref, pack.BuildOptions{DryRun: true})
	if err == nil || !strings.Contains(err.Error(), "1 unsupported value(s)") || !strings.Contains(err.Error(), `type "AAA"`) {
		t.Fatalf("err = %v, want the unsupported value refused", err)
	}
}
