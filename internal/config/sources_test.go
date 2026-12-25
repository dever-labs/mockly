package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadWithSources(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) string {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("page.txt", "p")
	write("site/index.html", "i")
	write("extra/pages/b.txt", "b")
	write("extra/pages/seq.txt", "s")
	extra := write("extra/a.yaml", `protocols:
  http:
    mocks:
      - id: b
        request: {method: GET, path: /b}
        response: {status: 200, body: {file: pages/b.txt}}
        sequence:
          - {status: 200, body: {file: pages/seq.txt}}
`)
	main := write("mockly.yaml", `include: ["extra/*.yaml"]
protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: page
        request: {method: GET, path: /page}
        response: {status: 200, body: {file: page.txt}}
      - id: site
        request: {method: GET, path: /site}
        response: {status: 200, body: {dir: site}}
      - id: literal
        request: {method: GET, path: /l}
        response: {status: 200, body: hello}
`)

	cfg, src, err := LoadWithSources(main)
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := Load(main); err != nil || !reflect.DeepEqual(cfg, plain) {
		t.Fatalf("LoadWithSources loaded something else than Load (%v)", err)
	}
	want := &Sources{
		Files:     []string{main, extra},
		BodyFiles: []string{filepath.Join(dir, "page.txt"), filepath.Join(dir, "extra", "pages", "b.txt"), filepath.Join(dir, "extra", "pages", "seq.txt")},
		BodyDirs:  []string{filepath.Join(dir, "site")},
	}
	if !reflect.DeepEqual(src, want) {
		t.Fatalf("sources = %+v\nwant      %+v", src, want)
	}

	// A load that fails still says what it got to.
	if err := os.Remove(filepath.Join(dir, "page.txt")); err != nil {
		t.Fatal(err)
	}
	cfg, src, err = LoadWithSources(main)
	if err == nil || cfg != nil || !strings.Contains(err.Error(), "page.txt") {
		t.Fatalf("load with a missing body file: cfg = %v, err = %v", cfg, err)
	}
	if !reflect.DeepEqual(src.Files, []string{main}) || !reflect.DeepEqual(src.BodyFiles, want.BodyFiles[:1]) || !reflect.DeepEqual(src.BodyDirs, want.BodyDirs) {
		t.Fatalf("sources of a failed load = %+v", src)
	}

	// A config that does not exist loads as the defaults, from that path.
	nowhere := filepath.Join(dir, "nope.yaml")
	if _, src, err = LoadWithSources(nowhere); err != nil || !reflect.DeepEqual(src.Files, []string{nowhere}) {
		t.Fatalf("missing config: sources = %+v, err = %v", src, err)
	}
}
