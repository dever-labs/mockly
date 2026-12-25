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

// TestCheckPublishable: the local check before an upload refuses what the
// registry would refuse — in particular the two things that used to be
// found out only after the whole tarball had been sent.
func TestCheckPublishable(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	stageFile := func(tb []byte) string {
		p := filepath.Join(t.TempDir(), "pack.tar.gz")
		if err := os.WriteFile(p, tb, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	const entrypoint = "protocols: {}\n"
	craft := func(manifest, info string) string {
		return stageFile(craftTarball(t, []tarEntry{
			{name: "manifest.json", body: manifest},
			{name: "info.json", body: info},
			{name: "CHECKSUMS.sha256", body: strings.TrimPrefix(pack.DigestBytes([]byte(entrypoint)), "sha256-") + "  mockly.yaml\n"},
			{name: "mockly.yaml", body: entrypoint},
		}))
	}
	const (
		okManifest = `{"schema_version":1,"name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{}}`
		okInfo     = `{"schema_version":1,"name":"team/api","tag":"1.0.0"}`
	)

	info, err := pack.CheckPublishable(ref, craft(okManifest, okInfo))
	if err != nil || info.Manifest.Name != "team/api" || info.Tarball.SHA256 == "" {
		t.Fatalf("a publishable pack: %+v, %v", info, err)
	}
	for name, tc := range map[string]struct {
		path string
		ref  pack.Reference
		want string
	}{
		"info.json names another pack":    {craft(okManifest, `{"schema_version":1,"name":"team/other","tag":"1.0.0"}`), ref, "info.json names team/other:1.0.0"},
		"info.json names another version": {craft(okManifest, `{"schema_version":1,"name":"team/api","tag":"9.9.9"}`), ref, "info.json names team/api:9.9.9"},
		"manifest names another pack":     {craft(strings.Replace(okManifest, "team/api", "team/other", 1), okInfo), ref, "built as team/other:1.0.0"},
		"not a pack":                      {stageFile([]byte("not a tarball")), ref, "gzip"},
		"a reference that is a range":     {craft(okManifest, okInfo), mustRef(t, "reg.example/team/api:^1.0.0"), "exact version"},
		"info.json larger than clients read": {craft(okManifest,
			`{"schema_version":1,"name":"team/api","tag":"1.0.0","description":"`+strings.Repeat("d", 4<<20)+`"}`), ref, "limit"},
	} {
		_, err := pack.CheckPublishable(tc.ref, tc.path)
		if !errors.Is(err, pack.ErrInvalidPack) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want ErrInvalidPack mentioning %q", name, err, tc.want)
		}
	}
	if _, err := pack.CheckPublishable(ref, filepath.Join(t.TempDir(), "missing.tar.gz")); err == nil || errors.Is(err, pack.ErrInvalidPack) {
		t.Errorf("a missing file: err = %v, want a plain file error", err)
	}

	// It agrees with the registry: what it refuses, PublishFile refuses, and
	// the other way round.
	l := pack.Layout{Root: t.TempDir()}
	for _, path := range []string{craft(okManifest, okInfo), craft(okManifest, `{"schema_version":1,"name":"team/other","tag":"1.0.0"}`)} {
		_, checkErr := pack.CheckPublishable(ref, path)
		_, publishErr := l.PublishFile(ref, path, "", time.Now())
		if (checkErr == nil) != (publishErr == nil) {
			t.Errorf("CheckPublishable says %v, PublishFile says %v", checkErr, publishErr)
		}
	}
}
