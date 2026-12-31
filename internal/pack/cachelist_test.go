package pack_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

func TestListAndRemoveCached(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	if got, err := pack.ListCached(); err != nil || len(got) != 0 {
		t.Fatalf("no cache: %v, %v", got, err)
	}
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	reg.publish("team/api:2.0.0", "v2", 8080)
	if _, _, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:1.0.0")), nil, pack.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:2.0.0")), nil, pack.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	root, err := pack.PacksRoot()
	if err != nil {
		t.Fatal(err)
	}
	// Neither a staging directory nor a stray file is an entry.
	if err := os.Mkdir(filepath.Join(root, "."+strings.Repeat("0", 64)+".tmp-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "README"), "x")

	got, err := pack.ListCached()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Tag() != "2.0.0" || got[1].Tag() != "1.0.0" || got[0].Name() != "team/api" || got[0].Size <= 0 {
		t.Fatalf("ListCached = %+v", got)
	}
	if err := got[0].Pack.Verify(); err != nil {
		t.Fatal(err)
	}

	if err := pack.RemoveCached(context.Background(), got[0].Integrity); err != nil {
		t.Fatal(err)
	}
	if err := pack.RemoveCached(context.Background(), got[0].Integrity); err != nil {
		t.Fatalf("removing a missing entry: %v", err)
	}
	if err := pack.RemoveCached(context.Background(), "sha256-../../x"); err == nil {
		t.Fatal("a malformed digest was accepted")
	}
	if left, _ := pack.ListCached(); len(left) != 1 || left[0].Tag() != "1.0.0" {
		t.Fatalf("after RemoveCached: %+v", left)
	}
}

func TestListBuilds(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	for _, tag := range []string{"1.0.0", "1.1.0", "2.0.0", "latest"} {
		path, err := pack.BuildStorePath(mustRef(t, "reg.example/team/api:"+tag))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, "x")
	}
	tags := func(ref string) []string {
		t.Helper()
		bs, err := pack.ListBuilds(mustRef(t, ref))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, b := range bs {
			out = append(out, b.Ref.Tag)
		}
		return out
	}
	if got := tags("reg.example/team/api"); len(got) != 4 {
		t.Fatalf("no tag: %v", got)
	}
	if got := tags("reg.example/team/api:^1.0.0"); len(got) != 2 {
		t.Fatalf("^1.0.0: %v", got)
	}
	if got := tags("other.example/team/api"); len(got) != 0 {
		t.Fatalf("another host: %v", got)
	}
}
