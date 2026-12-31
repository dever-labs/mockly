package mocklydriver

import (
	"strings"
	"testing"
)

// The cases of mockly's own reference tests (internal/pack/ref_test.go)
// that decide the id.
var packIDCases = []struct{ ref, want string }{
	{"payments-team/payments-api", "mockly-packs.dever.dk/payments-team/payments-api"},
	{"payments-team/payments-api:2.3.0", "mockly-packs.dever.dk/payments-team/payments-api"},
	{"mockly-registry.acme.internal/payments-team/payments-api:^2.3.0", "mockly-registry.acme.internal/payments-team/payments-api"},
	{"localhost:5000/ns/name:1.0.0", "localhost:5000/ns/name"},
	{"localhost/ns/name", "localhost/ns/name"},
	{"acme.example/a/b:~1.4.0", "acme.example/a/b"},
	{"a.io/ns/name:latest", "a.io/ns/name"},
	{"a.io/ns/name:1.2.3-rc.1", "a.io/ns/name"},
	{"a.io/my.ns/my-name_v2", "a.io/my.ns/my-name_v2"},
	{"[::1]:5000/ns/name:1.0.0", "[::1]:5000/ns/name"},
	{"  acme/api:^1.0.0  ", "mockly-packs.dever.dk/acme/api"},
	{"[::1]/ns/n", "[::1]/ns/n"},
	{"a/b#frag", "mockly-packs.dever.dk/a/b"},
	{"A.Example.COM/ns/name:1.0.0", "A.Example.COM/ns/name"},
}

var packIDErrors = []string{
	"", "   ", "just-a-name", "a.io/too/many/segments", "a.io/ns/name:",
	"a.io/UPPER/name", "a.io/ns/Name", "a.io/ns/-bad", "a.io/ns/bad-", "acme/api\n:1.0.0",
}

func TestPackID(t *testing.T) {
	t.Setenv("MOCKLY_DEFAULT_REGISTRY_HOST", "")
	for _, tc := range packIDCases {
		got, err := PackID(tc.ref)
		if err != nil || got != tc.want {
			t.Errorf("PackID(%q) = %q, %v; want %q", tc.ref, got, err, tc.want)
		}
	}
	for _, ref := range packIDErrors {
		if got, err := PackID(ref); err == nil {
			t.Errorf("PackID(%q) = %q, want an error", ref, got)
		}
	}
}

func TestPackIDDefaultHostOverride(t *testing.T) {
	t.Setenv("MOCKLY_DEFAULT_REGISTRY_HOST", " my.internal.registry ")
	if got, _ := PackID("team/api:1.0.0"); got != "my.internal.registry/team/api" {
		t.Errorf("host-less ref = %q", got)
	}
	if got, _ := PackID("other.host/team/api:1.0.0"); got != "other.host/team/api" {
		t.Errorf("explicit host = %q", got)
	}
	if got, _ := PackIDWithDefaultHost("team/api", "packs.acme.internal"); got != "packs.acme.internal/team/api" {
		t.Errorf("PackIDWithDefaultHost = %q", got)
	}
}

func TestPackEntriesAreWrittenToTheConfig(t *testing.T) {
	_, rec := startFake(t, Options{
		Packs: []string{"a/plain:1.0.0"},
		PackEntries: []PackEntry{
			{Ref: "localhost:5000/acme/hooks:1.0.0", PortOffset: 100, PathPrefix: "/hooks", Allow: []string{AllowWebhooks, AllowLocalNetwork}},
			{Ref: "team/o'neil"},
		},
	}, "")
	want := "packs:\n" +
		"  - ref: 'a/plain:1.0.0'\n" +
		"  - ref: 'localhost:5000/acme/hooks:1.0.0'\n" +
		"    path_prefix: '/hooks'\n" +
		"    port_offset: 100\n" +
		"    allow: ['webhooks', 'local-network']\n" +
		"  - ref: 'team/o''neil'\n"
	if !strings.Contains(rec.Config, want) {
		t.Errorf("config missing\n%s\ngot:\n%s", want, rec.Config)
	}
}

func TestInvalidPackEntriesAreRejectedBeforeStarting(t *testing.T) {
	t.Setenv("MOCKLY_BINARY_PATH", "/nonexistent/mockly")
	for _, tc := range []struct {
		entry PackEntry
		want  string
	}{
		{PackEntry{Ref: " "}, "ref must not be empty"},
		{PackEntry{Ref: "a/b", PortOffset: -1}, "port_offset -1 is out of range"},
		{PackEntry{Ref: "a/b", PortOffset: 65535}, "port_offset 65535 is out of range"},
		{PackEntry{Ref: "a/b", PathPrefix: "orders"}, "path_prefix"},
		{PackEntry{Ref: "a/b", PathPrefix: "/orders/"}, "path_prefix"},
		{PackEntry{Ref: "a/b", PathPrefix: "/a//b"}, "path_prefix"},
		{PackEntry{Ref: "a/b", PathPrefix: "/a/.."}, "path_prefix"},
		{PackEntry{Ref: "a/b", PathPrefix: "/{id}"}, "path_prefix"},
		{PackEntry{Ref: "a/b", PathPrefix: "/orders\n"}, "path_prefix"},
		{PackEntry{Ref: "a/b", Allow: []string{"webhook"}}, `unknown capability "webhook"`},
		{PackEntry{Ref: "a/b", Allow: []string{AllowLocalNetwork}}, "needs"},
	} {
		if _, err := Create(Options{PackEntries: []PackEntry{tc.entry}}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Create(%+v) error = %v, want %q", tc.entry, err, tc.want)
		}
	}
	for _, ok := range []PackEntry{
		{Ref: "a/b", PortOffset: 65534, PathPrefix: "/api/v2.1~x_y-z", Allow: []string{AllowSNMPTraps, AllowLocalNetwork, AllowGlobalFaults}},
		{Ref: "a/b", Allow: []string{AllowWebhooks, AllowWebhooks}}, // duplicates are fine, as in mockly
	} {
		if err := ok.Validate(); err != nil {
			t.Errorf("Validate(%+v) = %v", ok, err)
		}
	}
}
