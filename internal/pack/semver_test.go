package pack_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestPackVersionGrammar pins what a pack version is: semver without build
// metadata, with bounded numbers. Each version is tried as an exact tag and
// as the base of both kinds of range.
func TestPackVersionGrammar(t *testing.T) {
	nines := func(n int) string { return strings.Repeat("9", n) }
	for version, ok := range map[string]bool{
		"0.0.0":                    true,
		"1.2.3":                    true,
		"1.2.3-rc.1":               true,
		"1.2.3-alpha-beta.0.x7":    true,
		"1.2.3-0":                  true,
		nines(9) + ".0.0":          true,
		"0." + nines(9) + ".0":     true,
		"0.0." + nines(9):          true,
		"1.0.0-" + nines(18):       true,
		"1.0.0-rc." + nines(18):    true,
		"1.0.0-" + nines(30) + "a": true, // alphanumeric: compared as text, so unbounded
		"1.0.0+build":              false,
		"1.0.0+aaa":                false,
		"1.0.0-rc.1+build.5":       false,
		"1.0.0+":                   false,
		nines(10) + ".0.0":         false,
		"0." + nines(10) + ".0":    false,
		"0.0." + nines(10):         false,
		"99999999999999999999.0.0": false,
		"1.0.0-" + nines(19):       false,
		"1.0.0-rc." + nines(19):    false,
		"01.0.0":                   false,
		"1.00.0":                   false,
		"1.0.01":                   false,
		"1.0.0-01":                 false,
		"1.0":                      false,
		"v1.0.0":                   false,
		"1.0.0-":                   false,
		"1.0.0-a..b":               false,
	} {
		for _, prefix := range []string{"", "^", "~"} {
			_, err := pack.ParseReference("reg.example/team/api:" + prefix + version)
			if (err == nil) != ok {
				t.Errorf("tag %q: err = %v, want accepted: %v", prefix+version, err, ok)
			}
		}
	}

	// The two refusals that are not obvious say why.
	_, err := pack.ParseReference("reg.example/team/api:1.0.0+aaa")
	if err == nil || !strings.Contains(err.Error(), "build metadata") {
		t.Errorf("build metadata: err = %v", err)
	}
	_, err = pack.ParseReference("reg.example/team/api:^99999999999999999999.0.0")
	if err == nil || !strings.Contains(err.Error(), "at most 9 digits") {
		t.Errorf("huge number: err = %v", err)
	}
}

// TestBuildMetadataCannotShadowAVersion is the regression test for
// "1.0.0+aaa" tying with "1.0.0" for every range and for latest: which of
// the two a client installed depended on the order of the index.
func TestBuildMetadataCannotShadowAVersion(t *testing.T) {
	ref := func(tag string) pack.Reference {
		return pack.Reference{Host: "reg.example", Namespace: "team", Name: "api", Tag: tag}
	}
	for _, available := range [][]string{
		{"1.0.0+aaa", "1.0.0", "0.9.0"},
		{"1.0.0", "1.0.0+aaa", "0.9.0"},
		{"0.9.0", "1.0.0+zzz", "1.0.0", "1.0", "v1.0.0", "1.0.0.0", "01.0.0"},
	} {
		for _, tag := range []string{"", "latest", "^1.0.0", "~1.0.0", "1.0.0", "^0.9.0"} {
			want := "1.0.0"
			if tag == "^0.9.0" {
				want = "0.9.0"
			}
			got, err := pack.ResolveTag(ref(tag), available)
			if err != nil || got != want {
				t.Errorf("ResolveTag(%q, %v) = %q, %v; want %q", tag, available, got, err, want)
			}
		}
	}
	// Tags that are not pack versions are not versions at all.
	for _, available := range [][]string{{"1.0.0+aaa"}, {"1.0"}, {"v1.0.0"}, {"99999999999999999999.0.0"}} {
		if got, err := pack.ResolveTag(ref(""), available); err == nil {
			t.Errorf("ResolveTag(latest, %v) = %q, want an error", available, got)
		}
	}

	// Neither Build nor a registry takes one, however the Reference came
	// about.
	l := pack.Layout{Root: t.TempDir()}
	plain := mustRef(t, "reg.example/team/api:1.0.0")
	tb := buildTarball(t, plain, "x")
	for _, tag := range []string{"1.0.0+aaa", "99999999999999999999.0.0", "1.0.0-" + strings.Repeat("9", 19)} {
		_, err := l.Publish(ref(tag), tb, time.Now())
		if !errors.Is(err, pack.ErrInvalidPack) {
			t.Errorf("Publish as %s: err = %v, want ErrInvalidPack", tag, err)
		}
		if err := l.ImportFile(ref(tag), nil, nil, "/nonexistent", time.Now()); err == nil || !strings.Contains(err.Error(), "version tag") {
			t.Errorf("ImportFile as %s: err = %v", tag, err)
		}
		if _, err := pack.Build(sampleSource(t), ref(tag), pack.BuildOptions{DryRun: true}); err == nil || !strings.Contains(err.Error(), "invalid tag") {
			t.Errorf("Build as %s: err = %v", tag, err)
		}
	}
	if _, err := l.Publish(ref("1.0.0+aaa"), tb, time.Now()); err == nil || !strings.Contains(err.Error(), "build metadata") {
		t.Errorf("Publish with build metadata: err = %v", err)
	}
}

// TestVersionRefusalsSayWhy: a refused version that is recognisably an
// attempt at one says what is wrong with it, and an exact tag's refusal
// doesn't talk about ranges.
func TestVersionRefusalsSayWhy(t *testing.T) {
	for version, want := range map[string]string{
		"01.1.0":                           "leading zeros are not allowed in a version (01.1.0)",
		"1.00.0":                           "leading zeros are not allowed in a version (1.00.0)",
		"1.0.01":                           "leading zeros are not allowed in a version (1.0.01)",
		"1.0.0-01":                         "leading zeros are not allowed in a version (1.0.0-01)",
		"1.0":                              "a version is three numbers, MAJOR.MINOR.PATCH (1.0)",
		"1.0.0.0":                          "a version is three numbers, MAJOR.MINOR.PATCH (1.0.0.0)",
		"v1.0.0":                           `a version has no "v" prefix (v1.0.0)`,
		"1.0.0-":                           "a prerelease is dot-separated identifiers, none of them empty (1.0.0-)",
		"1.0.0-a..b":                       "a prerelease is dot-separated identifiers, none of them empty (1.0.0-a..b)",
		"1.0.0-rc_1":                       `a prerelease may contain only letters, digits, "-" and "." (1.0.0-rc_1)`,
		"1.0.0-" + strings.Repeat("9", 19): "a numeric prerelease identifier may have at most 18 digits",
	} {
		_, err := pack.ParseReference("reg.example/team/api:" + version)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("tag %s: err = %v, want it to say %q", version, err, want)
			continue
		}
		if strings.Contains(err.Error(), "range") {
			t.Errorf("tag %s: the refusal of an exact tag mentions ranges: %v", version, err)
		}
		if _, err := pack.ParseReference("reg.example/team/api:^" + version); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("range ^%s: err = %v, want it to say %q", version, err, want)
		}
	}
	// Publishing names the reason too.
	l := pack.Layout{Root: t.TempDir()}
	ref := pack.Reference{Host: "reg.example", Namespace: "team", Name: "api", Tag: "01.1.0"}
	if _, err := l.Publish(ref, nil, time.Now()); err == nil || !strings.Contains(err.Error(), "leading zeros are not allowed in a version (01.1.0)") {
		t.Errorf("Publish 01.1.0: err = %v", err)
	}
	// Not recognisably a version: the generic message still applies.
	if _, err := pack.ParseReference("reg.example/team/api:banana"); err == nil || !strings.Contains(err.Error(), "expected exact semver") {
		t.Errorf("tag banana: err = %v", err)
	}
}
