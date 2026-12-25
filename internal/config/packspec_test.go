package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
)

// A packs: entry is decoded strictly: a misspelt key is an error, not a
// remap or a permission that silently does not apply. The rest of the file
// stays lenient.
func TestPacksEntriesAreDecodedStrictly(t *testing.T) {
	load := func(y string) (*config.Config, error) {
		p := filepath.Join(t.TempDir(), "mockly.yaml")
		if err := os.WriteFile(p, []byte(y), 0o600); err != nil {
			t.Fatal(err)
		}
		return config.Load(p)
	}
	cfg, err := load("some_future_key: 1\npacks:\n  - ref: team/api:1.0.0\n    path_prefix: /pay\n    port_offset: 100\n    allow: [webhooks, local-network]\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []config.PackSpec{{Ref: "team/api:1.0.0", PathPrefix: "/pay", PortOffset: 100, Allow: []string{"webhooks", "local-network"}}}
	if !reflect.DeepEqual(cfg.Packs, want) {
		t.Fatalf("packs = %+v", cfg.Packs)
	}
	for _, bad := range []string{"prefix: /pay", "offset: 1", "allowed: [webhooks]", "path-prefix: /x"} {
		_, err := load("packs:\n  - ref: team/api:1.0.0\n    " + bad + "\n")
		key, _, _ := strings.Cut(bad, ":")
		if err == nil || !strings.Contains(err.Error(), `unknown key "`+key+`"`) || !strings.Contains(err.Error(), "ref, path_prefix, port_offset, allow") {
			t.Errorf("%q: err = %v, want the unknown key named", bad, err)
		}
	}
	if _, err := load("packs:\n  - team/api:1.0.0\n"); err == nil || !strings.Contains(err.Error(), "ref:") {
		t.Errorf("a bare string entry: err = %v", err)
	}
}
