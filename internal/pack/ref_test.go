package pack_test

import (
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

func TestParseReference(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want pack.Reference
	}{
		{
			name: "host-less defaults to public registry, latest",
			in:   "payments-team/payments-api",
			want: pack.Reference{Host: "mockly-packs.dever.dk", Namespace: "payments-team", Name: "payments-api"},
		},
		{
			name: "host-less with exact tag",
			in:   "payments-team/payments-api:2.3.0",
			want: pack.Reference{Host: "mockly-packs.dever.dk", Namespace: "payments-team", Name: "payments-api", Tag: "2.3.0"},
		},
		{
			name: "explicit host via dot",
			in:   "mockly-registry.acme.internal/payments-team/payments-api:^2.3.0",
			want: pack.Reference{Host: "mockly-registry.acme.internal", Namespace: "payments-team", Name: "payments-api", Tag: "^2.3.0"},
		},
		{
			name: "explicit host with port",
			in:   "localhost:5000/ns/name:1.0.0",
			want: pack.Reference{Host: "localhost:5000", Namespace: "ns", Name: "name", Tag: "1.0.0"},
		},
		{
			name: "bare localhost is a host",
			in:   "localhost/ns/name",
			want: pack.Reference{Host: "localhost", Namespace: "ns", Name: "name"},
		},
		{
			name: "tilde range",
			in:   "acme.example/a/b:~1.4.0",
			want: pack.Reference{Host: "acme.example", Namespace: "a", Name: "b", Tag: "~1.4.0"},
		},
		{
			name: "explicit latest tag",
			in:   "a.io/ns/name:latest",
			want: pack.Reference{Host: "a.io", Namespace: "ns", Name: "name", Tag: "latest"},
		},
		{
			name: "inline single-mock fragment",
			in:   "mockly-packs.dever.dk/acme/legacy-orders:1.0.2#get-order",
			want: pack.Reference{Host: "mockly-packs.dever.dk", Namespace: "acme", Name: "legacy-orders", Tag: "1.0.2", MockID: "get-order"},
		},
		{
			name: "prerelease semver tag",
			in:   "a.io/ns/name:1.2.3-rc.1",
			want: pack.Reference{Host: "a.io", Namespace: "ns", Name: "name", Tag: "1.2.3-rc.1"},
		},
		{
			name: "dotted segment names",
			in:   "a.io/my.ns/my-name_v2",
			want: pack.Reference{Host: "a.io", Namespace: "my.ns", Name: "my-name_v2"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pack.ParseReference(tc.in)
			if err != nil {
				t.Fatalf("ParseReference(%q) unexpected error: %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("ParseReference(%q)\n got  %+v\n want %+v", tc.in, got, tc.want)
			}
		})
	}
}

func TestParseReferenceErrors(t *testing.T) {
	bad := []string{
		"",                        // empty
		"   ",                     // blank
		"just-a-name",             // only one segment, no host
		"a.io/too/many/segments",  // >2 after host
		"a.io/ns/name:",           // empty tag
		"a.io/ns/name#",           // empty fragment
		"a.io/ns/name:1.2",        // not full semver
		"a.io/ns/name:v1.2.3",     // leading v not allowed
		"a.io/ns/name:^1.2",       // range base not semver
		"a.io/ns/name:~bogus",     // range base not semver
		"a.io/ns/name:not-semver", // junk tag
		"a.io/UPPER/name",         // uppercase namespace
		"a.io/ns/Name",            // uppercase name
		"a.io/ns/-bad",            // leading dash
		"a.io/ns/bad-",            // trailing dash
		"../ns/name",              // host must not be a path element
		"..:5000/ns/name",         // ... with or without a port
		"a..io/ns/name",           // empty host label
		".a.io/ns/name",           // leading dot
		"-a.io/ns/name",           // label starts with a dash
		"a.io:/ns/name",           // empty port
		"a.io:http/ns/name",       // non-numeric port
		"a.io:0/ns/name",          // port out of range
		"a.io:65536/ns/name",      // port out of range
		"user@a.io/ns/name",       // userinfo
		"a.io\\x/ns/name",         // backslash
		"a_b.io/ns/name",          // underscore is not a hostname character
		"[::1/ns/name",            // unterminated IPv6 literal
		"[a.io]:5000/ns/name",     // brackets around a non-IPv6 host
		"[::1]x/ns/name",          // junk after an IPv6 literal
	}
	for _, in := range bad {
		t.Run(in, func(t *testing.T) {
			if got, err := pack.ParseReference(in); err == nil {
				t.Errorf("ParseReference(%q) expected error, got %+v", in, got)
			}
		})
	}
}

func TestParseReferenceHosts(t *testing.T) {
	for _, host := range []string{
		"a.io", "A.Example.COM", "localhost", "localhost:5000", "my-reg.acme.internal:5000",
		"127.0.0.1:8080", "10.0.0.1", "[::1]:5000", "[2001:db8::1]",
	} {
		got, err := pack.ParseReference(host + "/ns/name:1.0.0")
		if err != nil {
			t.Errorf("ParseReference(%s/ns/name:1.0.0): %v", host, err)
			continue
		}
		if got.Host != host {
			t.Errorf("host = %q, want %q", got.Host, host)
		}
	}
}

func TestDefaultRegistryHostEnvIsValidated(t *testing.T) {
	t.Setenv("MOCKLY_DEFAULT_REGISTRY_HOST", "../evil")
	if got, err := pack.ParseReference("team/api:1.0.0"); err == nil {
		t.Fatalf("expected error for an invalid default host, got %+v", got)
	}
}

func TestDefaultRegistryHostEnvOverride(t *testing.T) {
	t.Setenv("MOCKLY_DEFAULT_REGISTRY_HOST", "my.internal.registry")

	// Host-less reference picks up the override.
	got, err := pack.ParseReference("team/api:1.0.0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Host != "my.internal.registry" {
		t.Errorf("host-less ref host = %q, want override %q", got.Host, "my.internal.registry")
	}

	// An explicit host always wins over the env override.
	got, err = pack.ParseReference("other.host/team/api:1.0.0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.Host != "other.host" {
		t.Errorf("explicit-host ref host = %q, want %q", got.Host, "other.host")
	}
}

func TestReferenceClassifiers(t *testing.T) {
	tests := []struct {
		tag                      string
		isLatest, isRange, exact bool
	}{
		{"", true, false, false},
		{"latest", true, false, false},
		{"2.3.0", false, false, true},
		{"^2.3.0", false, true, false},
		{"~2.3.0", false, true, false},
	}
	for _, tc := range tests {
		r := pack.Reference{Host: "h.io", Namespace: "ns", Name: "n", Tag: tc.tag}
		if r.IsLatest() != tc.isLatest || r.IsRange() != tc.isRange || r.IsExact() != tc.exact {
			t.Errorf("tag %q: IsLatest=%v IsRange=%v IsExact=%v; want %v %v %v",
				tc.tag, r.IsLatest(), r.IsRange(), r.IsExact(), tc.isLatest, tc.isRange, tc.exact)
		}
	}
}

func TestReferenceStringAndRepository(t *testing.T) {
	tests := []struct{ in, wantString, wantRepo string }{
		{"team/api", "mockly-packs.dever.dk/team/api", "team/api"},
		{"team/api:2.3.0", "mockly-packs.dever.dk/team/api:2.3.0", "team/api"},
		{"h.io/ns/n:^1.0.0", "h.io/ns/n:^1.0.0", "ns/n"},
		{"h.io/ns/n:1.0.0#m1", "h.io/ns/n:1.0.0#m1", "ns/n"},
	}
	for _, tc := range tests {
		r, err := pack.ParseReference(tc.in)
		if err != nil {
			t.Fatalf("ParseReference(%q): %v", tc.in, err)
		}
		if got := r.String(); got != tc.wantString {
			t.Errorf("Reference(%q).String() = %q, want %q", tc.in, got, tc.wantString)
		}
		if got := r.Repository(); got != tc.wantRepo {
			t.Errorf("Reference(%q).Repository() = %q, want %q", tc.in, got, tc.wantRepo)
		}
	}
}

// Round-trip: a canonical String() must re-parse to the same Reference.
func TestReferenceRoundTrip(t *testing.T) {
	for _, in := range []string{
		"mockly-packs.dever.dk/team/api",
		"h.io/ns/n:2.3.0",
		"h.io/ns/n:^2.3.0",
		"localhost:5000/ns/n:1.0.0",
		"h.io/ns/n:1.0.0#mock-x",
	} {
		r1, err := pack.ParseReference(in)
		if err != nil {
			t.Fatalf("ParseReference(%q): %v", in, err)
		}
		r2, err := pack.ParseReference(r1.String())
		if err != nil {
			t.Fatalf("re-parse of %q: %v", r1.String(), err)
		}
		if r1 != r2 {
			t.Errorf("round-trip mismatch for %q: %+v vs %+v", in, r1, r2)
		}
	}
}
