package pack_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

func yankIndex(yanked ...string) *pack.Index {
	ix := &pack.Index{SchemaVersion: pack.SchemaVersion, Name: "team/api"}
	for i, tag := range []string{"1.0.0", "1.1.0", "1.2.0", "2.0.0-rc.1"} {
		v := pack.IndexVersion{Tag: tag, PublishedAt: time.Unix(int64(i), 0).UTC(), SHA256: strings.Repeat("a", 64)}
		for _, y := range yanked {
			name, removed := strings.CutSuffix(y, "!")
			if name == tag {
				v.Yanked, v.YankedReason, v.Removed = true, "why "+tag, removed
			}
		}
		ix.Versions = append(ix.Versions, v)
	}
	return ix
}

func TestResolveIndexSkipsYanked(t *testing.T) {
	for _, c := range []struct {
		tag     string
		yanked  []string
		want    string
		wantErr string
	}{
		{"latest", nil, "1.2.0", ""},
		{"latest", []string{"1.2.0"}, "1.1.0", ""},
		{"^1.0.0", []string{"1.2.0", "1.1.0"}, "1.0.0", ""},
		{"~1.2.0", []string{"1.2.0"}, "", "every version matching \"~1.2.0\" is yanked"},
		{"1.2.0", []string{"1.2.0"}, "1.2.0", ""}, // exact: yanked still resolves
		{"1.2.0", []string{"1.2.0!"}, "", "was removed from the registry: why 1.2.0"},
		{"^1.0.0", []string{"1.2.0!"}, "1.1.0", ""},
		{"latest", []string{"1.0.0", "1.1.0", "1.2.0"}, "2.0.0-rc.1", ""}, // only a prerelease left
	} {
		ref := mustRef(t, "reg.example/team/api:"+c.tag)
		got, err := pack.ResolveIndex(ref, yankIndex(c.yanked...))
		switch {
		case c.wantErr != "":
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%s with %v yanked: %q, %v; want error %q", c.tag, c.yanked, got, err, c.wantErr)
			}
		case err != nil || got != c.want:
			t.Errorf("%s with %v yanked: %q, %v; want %q", c.tag, c.yanked, got, err, c.want)
		}
	}
	if _, err := pack.ResolveIndex(mustRef(t, "reg.example/team/api:1.2.0"), yankIndex("1.2.0!")); !errors.Is(err, pack.ErrVersionRemoved) {
		t.Errorf("removed: %v does not match ErrVersionRemoved", err)
	}
}

// TestIndexShapes: an untouched index renders exactly as before (no new
// keys), and the new keys round-trip through what clients read.
func TestIndexShapes(t *testing.T) {
	plain := yankIndex()
	data, err := pack.MarshalIndex(plain)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"yanked", "removed", "deprecated"} {
		if strings.Contains(string(data), key) {
			t.Errorf("an index with nothing yanked has %q:\n%s", key, data)
		}
	}
	marked := yankIndex("1.1.0", "1.2.0!")
	marked.Deprecated = &pack.Deprecation{Message: "use team/api2", At: time.Unix(9, 0).UTC()}
	data, err = pack.MarshalIndex(marked)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pack.ParseIndexForTest(data)
	if err != nil {
		t.Fatal(err)
	}
	if v := got.Find("1.2.0"); !v.Yanked || !v.Removed || v.YankedReason != "why 1.2.0" || got.Deprecated == nil || got.Deprecated.Message != "use team/api2" {
		t.Errorf("round trip lost the flags: %+v %+v", v, got.Deprecated)
	}
	// Keys a later version may add are ignored, as these were by older
	// clients.
	future := strings.Replace(string(data), `"yanked": true`, `"yanked": true, "yanked_by": "someone", "yank_url": {"a": [1]}`, 1)
	if !strings.Contains(future, "yanked_by") {
		t.Fatal("fixture did not apply")
	}
	if _, err := pack.ParseIndexForTest([]byte(future)); err != nil {
		t.Errorf("an index with unknown keys: %v", err)
	}
	if _, err := pack.ParseIndexForTest([]byte(strings.Replace(string(data), `"yanked": true`, `"yanked": "yes"`, 1))); err == nil {
		t.Error("a non-boolean yanked was accepted")
	}
}

func TestMergeIndexTakesUpstreamFlags(t *testing.T) {
	local := yankIndex() // a mirror's pulled copies carry no flags
	up := yankIndex("1.2.0", "1.1.0!")
	up.Deprecated = &pack.Deprecation{Message: "moved"}
	merged, _, err := pack.MergeIndex(local, up)
	if err != nil {
		t.Fatal(err)
	}
	if v := merged.Find("1.2.0"); !v.Yanked {
		t.Errorf("1.2.0: %+v", v)
	}
	if v := merged.Find("1.1.0"); !v.Removed {
		t.Errorf("1.1.0: %+v", v)
	}
	if merged.Latest != "1.0.0" || merged.Deprecated == nil {
		t.Errorf("merged: latest %q deprecated %+v", merged.Latest, merged.Deprecated)
	}
}

func TestLayoutStateAndTombstone(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := pack.Layout{Root: t.TempDir()}
	publishVersions(t, l, base, "1.0.0", "1.1.0")
	ix, err := l.UpdateState("team", "api", func(ix *pack.Index, st *pack.PackState) error {
		v := ix.Find("1.1.0")
		st.Versions["1.1.0"] = &pack.VersionState{Yanked: true, Reason: "r", Removed: true, SHA256: v.SHA256, PublishedAt: v.PublishedAt}
		return nil
	})
	if err != nil || ix.Latest != "1.0.0" {
		t.Fatalf("UpdateState: %v %+v", err, ix)
	}
	if _, err := os.Stat(filepath.Join(l.Root, "v1/packs/team/api/1.1.0")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the removed version's files are still there: %v", err)
	}
	// A tombstone blocks the tag for good, even after the index is lost.
	if err := os.Remove(filepath.Join(l.Root, "v1/packs/team/api/index.json")); err != nil {
		t.Fatal(err)
	}
	ref := mustRef(t, "reg.example/team/api:1.1.0")
	if _, err := l.Publish(ref, buildTarball(t, ref, "other"), base); !errors.Is(err, pack.ErrVersionRemoved) {
		t.Errorf("publishing a removed tag: %v", err)
	}
	report, err := l.Reconcile("team", "api")
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Missing) > 0 {
		t.Errorf("the tombstone is reported missing: %s", report)
	}
	got, err := l.ReadIndex("team", "api")
	if err != nil {
		t.Fatal(err)
	}
	if v := got.Find("1.1.0"); v == nil || !v.Removed || v.YankedReason != "r" {
		t.Errorf("the tombstone was not rebuilt: %+v", v)
	}
	// Files that reappear (a restored backup) are deleted again.
	if err := os.MkdirAll(filepath.Join(l.Root, "v1/packs/team/api/1.1.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reconcile("team", "api"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(l.Root, "v1/packs/team/api/1.1.0")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a removed version's directory survived a reconcile: %v", err)
	}
	if _, err := l.UpdateState("team", "nope", func(*pack.Index, *pack.PackState) error { return nil }); !errors.Is(err, pack.ErrNoSuchPack) {
		t.Errorf("UpdateState of an unknown pack: %v", err)
	}
}
