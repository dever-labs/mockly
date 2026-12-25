package pack_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestPackFileRejectsUnknownKeys is the regression test for a misspelt key in
// pack.yaml being ignored: "descriptionn: typo" built a pack without a
// description, "includes:" one without its files.
func TestPackFileRejectsUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "pack.yaml"), "# metadata\ndescriptionn: typo\nlicense: MIT\nincludes: [x]\n")
	_, err := pack.LoadPackFile(dir)
	if err == nil {
		t.Fatal("a pack.yaml with unknown keys was accepted")
	}
	for _, want := range []string{"pack.yaml", `line 2: unknown key "descriptionn"`, `line 4: unknown key "includes"`, "description, license, tags, owner, entrypoint, mockly_min_version, include"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to mention %q", err, want)
		}
	}
	if _, err := pack.Build(dir, mustRef(t, "reg.example/team/api:1.0.0"), pack.BuildOptions{DryRun: true}); err == nil || !strings.Contains(err.Error(), `unknown key "descriptionn"`) {
		t.Fatalf("Build: err = %v", err)
	}

	// Every documented key, an empty file and a comment-only file still load.
	for _, ok := range []string{
		"description: d\nlicense: MIT\ntags: [a]\nowner: team\nentrypoint: mockly.yaml\nmockly_min_version: 1.0.0\ninclude: [\"fixtures/*\"]\n",
		"", "# nothing yet\n",
	} {
		writeFile(t, filepath.Join(dir, "pack.yaml"), ok)
		if _, err := pack.LoadPackFile(dir); err != nil {
			t.Fatalf("pack.yaml %q: %v", ok, err)
		}
	}
	// A value of the wrong type is still reported as the decoder words it.
	writeFile(t, filepath.Join(dir, "pack.yaml"), "tags: not-a-list\n")
	if _, err := pack.LoadPackFile(dir); err == nil || !strings.Contains(err.Error(), "line 1") {
		t.Fatalf("wrong type: err = %v", err)
	}
}
