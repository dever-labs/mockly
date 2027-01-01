package pack_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

func withMocklyVersion(t *testing.T, v string) {
	t.Helper()
	prev := pack.MocklyVersion
	pack.MocklyVersion = v
	t.Cleanup(func() { pack.MocklyVersion = prev })
}

// TestMocklyMinVersionIsEnforced: a pack requiring a newer mockly than the
// one running is refused, before its tarball is downloaded and also when it
// is already in the cache.
func TestMocklyMinVersionIsEnforced(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publishPack("team/api:1.0.0", "v1", 8080, "description: needs a new mockly\nmockly_min_version: 2.5.0\n")
	sp := specs(reg.ref("team/api:1.0.0"))

	withMocklyVersion(t, "v2.4.9")
	_, _, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
	want := reg.host + "/team/api:1.0.0 requires mockly 2.5.0 or newer, but this is mockly 2.4.9"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("too old: err = %v, want %q", err, want)
	}
	if n := reg.count(pack.TarballName); n != 0 {
		t.Fatalf("%d tarball(s) downloaded for a pack this mockly can't use", n)
	}

	for _, ok := range []string{"2.5.0", "v2.5.1", "3.0.0"} {
		pack.MocklyVersion = ok
		if _, _, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{}); err != nil {
			t.Fatalf("mockly %s: %v", ok, err)
		}
	}

	// Now cached and locked: an older binary sharing the cache is still
	// refused, in every mode.
	_, lock, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pack.MocklyVersion = "2.5.0-rc.1" // a prerelease of the minimum is older than it
	for _, mode := range []pack.Mode{pack.ModeLocked, pack.ModeFrozen, pack.ModeUpdate} {
		_, _, err := installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{Mode: mode})
		if err == nil || !strings.Contains(err.Error(), "requires mockly 2.5.0 or newer, but this is mockly 2.5.0-rc.1") {
			t.Fatalf("mode %d, warm cache: err = %v", mode, err)
		}
	}

	// A development build doesn't know its version, so it can't be held to
	// one: "(devel)", a pseudo-version between tags, a dirty tree.
	for _, dev := range []string{"(devel)", "v2.4.1-0.20260102150405-abcdef123456", "v0.0.0-20260102150405-abcdef123456", "v2.4.0+dirty"} {
		pack.MocklyVersion = dev
		if _, _, err := installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{}); err != nil {
			t.Fatalf("development build %q: %v", dev, err)
		}
	}
}

func TestCheckMinVersion(t *testing.T) {
	withMocklyVersion(t, "1.4.0")
	for min, wantErr := range map[string]string{
		"":         "",
		"1.4.0":    "",
		"1.3.9":    "",
		"v1.4.0":   "",
		"1.4":      "",
		"1.4.1":    "requires mockly 1.4.1 or newer",
		"2.0.0":    "requires mockly 2.0.0 or newer",
		"not-a-v":  "which is not a version",
		"1.4.0.0.": "which is not a version",
	} {
		err := pack.CheckMinVersion(&pack.Manifest{MocklyMinVersion: min}, "h.io/a/b:1.0.0")
		if (err == nil) != (wantErr == "") || (err != nil && !strings.Contains(err.Error(), wantErr)) {
			t.Errorf("min %q: err = %v, want %q", min, err, wantErr)
		}
	}
	if err := pack.CheckMinVersion(nil, "x"); err != nil {
		t.Errorf("nil manifest: %v", err)
	}
}

// TestPackFileRejectsBadMinVersion: the author finds out when packing.
func TestPackFileRejectsBadMinVersion(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "pack.yaml"), "mockly_min_version: latest\n")
	writeFile(t, filepath.Join(dir, "mockly.yaml"), sampleEntrypoint)
	ref, _ := pack.ParseReference("h.io/team/sample:1.0.0")
	if _, err := pack.Build(dir, ref, pack.BuildOptions{DryRun: true}); err == nil || !strings.Contains(err.Error(), "mockly_min_version") {
		t.Fatalf("err = %v", err)
	}
}

func TestBuildVersion(t *testing.T) {
	// Set by -ldflags "-X ...MocklyVersion=...", with or without the "v":
	// printed one way.
	for _, set := range []string{"v2.4.9", "2.4.9", " 2.4.9 "} {
		withMocklyVersion(t, set)
		if got := pack.BuildVersion(); got != "v2.4.9" {
			t.Errorf("BuildVersion() = %q with MocklyVersion %q", got, set)
		}
	}
	// A test binary has no module version of its own.
	withMocklyVersion(t, "")
	if got := pack.BuildVersion(); got != "(devel)" {
		t.Errorf("BuildVersion() = %q for a development build", got)
	}
}
