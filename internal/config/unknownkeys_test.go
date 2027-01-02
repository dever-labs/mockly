package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// loadKeys loads yaml as a mockly.yaml next to a body.txt, and returns its
// unknown keys.
func loadKeys(t *testing.T, yaml string) []UnknownKey {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "mockly.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "body.txt"), "body")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg.UnknownKeys()
}

func keyPaths(keys []UnknownKey) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k.Path
	}
	return out
}

func TestUnknownKeys_ReportedWithPathAndLine(t *testing.T) {
	keys := loadKeys(t, `
protocols:
  redis:
    enabled: true
    mocks:
      - id: get
        command: GET
        response:
          type: bulk
          value: x
          delay: 5ms
  http:
    enabled: true
    mocks:
      - id: a
        request: { method: GET, path: /a }
        reponse: { status: 200 }
mockly:
  api: { port: 9091, prot: 1 }
`)
	want := []string{
		"protocols.redis.mocks[0].response.delay",
		"protocols.http.mocks[0].reponse",
		"mockly.api.prot",
	}
	if got := keyPaths(keys); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("unknown keys = %v, want %v", got, want)
	}
	if keys[0].Line != 11 {
		t.Errorf("line of delay = %d, want 11", keys[0].Line)
	}
	if keys[1].Suggestion != "response" {
		t.Errorf("suggestion for reponse = %q, want response", keys[1].Suggestion)
	}
	if s := keys[1].String(); !strings.Contains(s, "mockly.yaml:17:") || !strings.Contains(s, `did you mean "response"?`) {
		t.Errorf("String() = %q, want file:line and the suggestion", s)
	}
	if keys[2].Suggestion != "port" {
		t.Errorf("suggestion for prot = %q, want port", keys[2].Suggestion)
	}
}

func TestUnknownKeys_NoneOnKnownShapes(t *testing.T) {
	// Free-form values (maps, interface{} fields), a custom-unmarshalled body
	// in both forms, durations, anchors and merge keys, packs: entries.
	keys := loadKeys(t, `
vars:
  anything_goes: x
x-defaults: &resp
  status: 200
protocols:
  http:
    enabled: true
    mocks:
      - id: a
        request:
          method: GET
          path: /a
          headers: { X-Any-Header: "1" }
        response:
          <<: *resp
          body: { file: body.txt }
          delay: 5ms
      - id: b
        request: { method: GET, path: /b }
        response: { status: 200, body: "plain" }
  redis:
    enabled: true
    mocks:
      - id: arr
        command: LRANGE
        response: { type: array, value: [a, { nested: map }] }
`)
	// x-defaults is an anchor holder, compose-style: not reported.
	if got := keyPaths(keys); len(got) != 0 {
		t.Fatalf("unknown keys = %v, want none", got)
	}
}

func TestUnknownKeys_HTTPBodyMapping(t *testing.T) {
	keys := loadKeys(t, `
protocols:
  http:
    enabled: true
    mocks:
      - id: a
        request: { method: GET, path: /a }
        response: { status: 200, body: { file: body.txt, fiel: x.txt } }
`)
	if got := keyPaths(keys); len(got) != 1 || got[0] != "protocols.http.mocks[0].response.body.fiel" {
		t.Fatalf("unknown keys = %v, want the misspelt body key", got)
	}
}

func TestUnknownKeys_MergeKeyContents(t *testing.T) {
	keys := loadKeys(t, `
protocols:
  http:
    enabled: true
    mocks:
      - id: a
        request: { method: GET, path: /a }
        response:
          <<: { status: 200, stauts: 201 }
`)
	if got := keyPaths(keys); len(got) != 1 || got[0] != "protocols.http.mocks[0].response.stauts" {
		t.Fatalf("unknown keys = %v, want the key merged in", got)
	}
}

func TestUnknownKeys_IncludesAndDirectoryMode(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "mockly.yaml"), "protocols:\n  http:\n    enabled: true\ninclude: [extra/*.yaml]\n")
	writeFile(t, filepath.Join(dir, "orders.yaml"), "protocols:\n  http:\n    mocks:\n      - id: o\n        requst: {}\n")
	writeFile(t, filepath.Join(dir, "extra", "more.yaml"), "protocols:\n  http:\n    mocks:\n      - id: m\n        sequence_exhaustd: loop\n")

	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	keys := cfg.UnknownKeys()
	if len(keys) != 2 {
		t.Fatalf("unknown keys = %v, want one from each included file", keys)
	}
	if filepath.Base(keys[0].File) != "orders.yaml" || keys[0].Path != "protocols.http.mocks[0].requst" {
		t.Errorf("first = %+v, want orders.yaml's requst", keys[0])
	}
	if filepath.Base(keys[1].File) != "more.yaml" || keys[1].Suggestion != "sequence_exhausted" {
		t.Errorf("second = %+v, want more.yaml's sequence_exhaustd", keys[1])
	}
}

func TestUnknownKeys_DoNotFailTheLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mockly.yaml")
	writeFile(t, path, "protocols:\n  dns:\n    enabled: true\n    mocks:\n      - { id: a, name: a.test, type: A, records: [1.2.3.4], tll: 5 }\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("an unknown key must not fail the load: %v", err)
	}
	if len(cfg.Protocols.DNS.Mocks) != 1 || len(cfg.UnknownKeys()) != 1 {
		t.Fatalf("mocks = %v, unknown keys = %v", cfg.Protocols.DNS.Mocks, cfg.UnknownKeys())
	}
	if cfg.UnknownKeys()[0].Suggestion != "ttl" {
		t.Errorf("suggestion = %q, want ttl", cfg.UnknownKeys()[0].Suggestion)
	}
}

func TestYAMLFields_InlineAndSkipped(t *testing.T) {
	type inner struct {
		B string `yaml:"b"`
	}
	type withInline struct {
		A      string `yaml:"a"`
		Hidden string `yaml:"-"`
		Plain  string
		In     inner `yaml:",inline"`
		hidden string
	}
	fields, anyKey := yamlFields(reflect.TypeOf(withInline{}))
	for _, k := range []string{"a", "plain", "b"} {
		if _, ok := fields[k]; !ok {
			t.Errorf("field %q missing from %v", k, fields)
		}
	}
	if _, ok := fields["hidden"]; ok || len(fields) != 3 || anyKey {
		t.Errorf("fields = %v anyKey = %v, want exactly a, plain, b", fields, anyKey)
	}
	_ = withInline{}.hidden

	type withInlineMap struct {
		A    string         `yaml:"a"`
		Rest map[string]any `yaml:",inline"`
	}
	if _, anyKey := yamlFields(reflect.TypeOf(withInlineMap{})); !anyKey {
		t.Error("an inline map takes every key")
	}
}

// Only top-level x- keys are anchor holders; deeper ones are unknown keys.
func TestUnknownKeys_XKeysOnlyAtTopLevel(t *testing.T) {
	keys := loadKeys(t, "x-anchors: {a: 1}\nx: 1\nprotocols:\n  x-http: {}\n")
	if got := keyPaths(keys); strings.Join(got, ",") != "x,protocols.x-http" {
		t.Fatalf("unknown keys = %v, want [x protocols.x-http]", got)
	}
}
