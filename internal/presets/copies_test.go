package presets_test

import (
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/dever-labs/mockly/internal/presets"
)

// TestConfigsPresetsMatchTheEmbeddedOnes: configs/presets/ holds copies of
// the embedded presets for "mockly start --config configs/presets/<name>.yaml"
// (see its README). They must be the same files, byte for byte — the copies
// had drifted (an older oauth2 flow, a non-streaming openai mock, ui.port).
// The embedded ones in this directory are the source.
func TestConfigsPresetsMatchTheEmbeddedOnes(t *testing.T) {
	copies, err := filepath.Glob("../../configs/presets/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var copied []string
	for _, c := range copies {
		copied = append(copied, filepath.Base(c))
	}
	var embedded []string
	for _, p := range presets.All {
		embedded = append(embedded, p.Filename)
	}
	sort.Strings(copied)
	sort.Strings(embedded)
	if len(copied) != len(embedded) {
		t.Fatalf("configs/presets has %v, the embedded presets are %v", copied, embedded)
	}
	for i := range copied {
		if copied[i] != embedded[i] {
			t.Fatalf("configs/presets has %v, the embedded presets are %v", copied, embedded)
		}
		want, err := presets.FS.ReadFile(embedded[i])
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join("../../configs/presets", copied[i]))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("configs/presets/%s differs from internal/presets/%s: copy the embedded one over it", copied[i], embedded[i])
		}
	}
}
