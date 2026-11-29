package pack_test

import (
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

func TestResolveTag(t *testing.T) {
	available := []string{"1.0.0", "2.0.0", "2.3.0", "2.3.1", "2.4.1", "3.0.0", "not-a-version"}

	tests := []struct {
		name    string
		tag     string
		want    string
		wantErr bool
	}{
		{"latest picks highest", "", "3.0.0", false},
		{"explicit latest", "latest", "3.0.0", false},
		{"exact present", "2.3.0", "2.3.0", false},
		{"exact absent", "2.9.9", "", true},
		{"caret stays below next major", "^2.3.0", "2.4.1", false},
		{"tilde stays within minor", "~2.3.0", "2.3.1", false},
		{"caret no match", "^9.0.0", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ref := pack.Reference{Host: "h.io", Namespace: "ns", Name: "n", Tag: tc.tag}
			got, err := pack.ResolveTag(ref, available)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ResolveTag(%q) = %q, want error", tc.tag, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveTag(%q) unexpected error: %v", tc.tag, err)
			}
			if got != tc.want {
				t.Errorf("ResolveTag(%q) = %q, want %q", tc.tag, got, tc.want)
			}
		})
	}
}

func TestResolveTagPrefersStableOverPrerelease(t *testing.T) {
	// A higher-sorting prerelease must not win over a stable release.
	ref := pack.Reference{Host: "h.io", Namespace: "ns", Name: "n"} // latest
	got, err := pack.ResolveTag(ref, []string{"2.3.0", "2.4.0-rc.1"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "2.3.0" {
		t.Errorf("latest = %q, want stable 2.3.0 over prerelease 2.4.0-rc.1", got)
	}

	// Ranges exclude prereleases (standard semver): ~2.4.0 does not pull
	// 2.4.0-rc.1, so with no stable match it errors rather than silently
	// resolving to a prerelease.
	refRange := pack.Reference{Host: "h.io", Namespace: "ns", Name: "n", Tag: "~2.4.0"}
	if got, err := pack.ResolveTag(refRange, []string{"2.3.0", "2.4.0-rc.1"}); err == nil {
		t.Errorf("~2.4.0 = %q, want error (prereleases excluded from ranges)", got)
	}
}

func TestResolveTagNoVersions(t *testing.T) {
	ref := pack.Reference{Host: "h.io", Namespace: "ns", Name: "n"}
	if _, err := pack.ResolveTag(ref, []string{"garbage", "also-bad"}); err == nil {
		t.Fatal("expected error when no semver versions are available")
	}
}
