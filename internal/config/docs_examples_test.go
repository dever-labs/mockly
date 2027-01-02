package config

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// configTopLevelKeys are the top-level keys of a mockly config. A ```yaml
// block in the docs whose top-level keys are all among them (and which has
// at least one) is a config example, and must load and validate cleanly.
var configTopLevelKeys = map[string]bool{
	"mockly": true, "protocols": true, "vars": true, "include": true, "scenarios": true, "packs": true,
}

// docExample is one ```yaml block from the docs.
type docExample struct {
	file string // relative to the repo root
	line int    // of the opening fence
	body string
}

func (e docExample) key() string { return fmt.Sprintf("%s:%d", e.file, e.line) }

// docsExamples returns every ```yaml block of the Markdown files under
// docs/ and of README.md.
func docsExamples(t *testing.T) []docExample {
	t.Helper()
	root := filepath.Join("..", "..")
	var files []string
	if err := filepath.WalkDir(filepath.Join(root, "docs"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".md") {
			files = append(files, path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	files = append(files, filepath.Join(root, "README.md"))
	sort.Strings(files)

	var out []docExample
	for _, path := range files {
		data, err := os.ReadFile(path) // #nosec G304 -- test reads the repo's own docs
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(root, path)
		sc := bufio.NewScanner(bytes.NewReader(data))
		var cur *docExample
		var indent string
		for n := 1; sc.Scan(); n++ {
			line := sc.Text()
			trimmed := strings.TrimSpace(line)
			switch {
			case cur == nil && (trimmed == "```yaml" || trimmed == "```yml"):
				indent = line[:strings.Index(line, "```")]
				cur = &docExample{file: filepath.ToSlash(rel), line: n}
			case cur != nil && trimmed == "```":
				out = append(out, *cur)
				cur = nil
			case cur != nil:
				cur.body += strings.TrimPrefix(line, indent) + "\n"
			}
		}
	}
	return out
}

// mockFragmentProtocol maps a doc to the protocol its bare mock-list
// examples ("- id: ..." blocks, cut out of a protocols.<name>.mocks: list)
// belong to.
var mockFragmentProtocol = map[string]string{
	"docs/getting-started/configuration.md": "http",
	"docs/protocols/graphql.md":             "graphql",
	"docs/protocols/http.md":                "http",
	"docs/protocols/mqtt.md":                "mqtt",
	"docs/protocols/nats.md":                "nats",
	"docs/protocols/webhooks.md":            "http",
	"docs/protocols/websocket.md":           "websocket",
}

// asConfig returns the example as a whole config: as written when it is
// one, wrapped into protocols.<name>.mocks when it is a list of mocks from a
// doc in mockFragmentProtocol; ok is false for anything else (a fragment of
// a mock, another tool's YAML).
func asConfig(ex docExample) (cfg string, ok bool) {
	if isConfigExample(ex.body) {
		return ex.body, true
	}
	var items []map[string]any
	if err := yaml.Unmarshal([]byte(ex.body), &items); err != nil || len(items) == 0 {
		return "", false
	}
	for _, it := range items {
		if _, ok := it["id"]; !ok {
			return "", false
		}
	}
	proto, ok := mockFragmentProtocol[ex.file]
	if !ok {
		return "", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "protocols:\n  %s:\n    enabled: true\n    mocks:\n", proto)
	for _, line := range strings.Split(strings.TrimRight(ex.body, "\n"), "\n") {
		b.WriteString("      " + line + "\n")
	}
	return b.String(), true
}

// isConfigExample reports whether body is (meant to be) a whole mockly
// config: a mapping whose top-level keys are all config keys.
func isConfigExample(body string) bool {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil || len(doc) == 0 {
		return false
	}
	for k := range doc {
		if !configTopLevelKeys[k] {
			return false
		}
	}
	return true
}

// TestDocsConfigExamples loads every config example in the docs the way
// `mockly config validate` does: it must parse, have no key Mockly ignores,
// and pass Validate. The docs are what users copy from. Blocks that are
// neither a whole config nor a list of mocks (a lone request:, fault: or
// auth: fragment, a pack.yaml, a registry config, CI YAML) are not checked:
// see asConfig.
func TestDocsConfigExamples(t *testing.T) {
	count := 0
	for _, ex := range docsExamples(t) {
		body, ok := asConfig(ex)
		if !ok {
			continue
		}
		count++
		t.Run(ex.key(), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "mockly.yaml")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			provideReferences(t, dir, body)
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("does not load: %v", err)
			}
			for _, k := range cfg.UnknownKeys() {
				t.Errorf("line %d of the example: unknown key %q%s", k.Line, k.Path, suggestion(k))
			}
			for _, err := range Validate(cfg) {
				t.Errorf("invalid: %v", err)
			}
		})
	}
	if count < 20 {
		t.Fatalf("found only %d config examples in the docs; is the extraction broken?", count)
	}
}

var (
	bodyRefPattern = regexp.MustCompile(`(?m)(?:^\s*|\{\s*)(file|dir):\s*["']?([^\s"'#},]+)`)
	envRefPattern  = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
)

// provideReferences creates what an example refers to outside itself, so it
// can be loaded on its own: the body.file/body.dir files, the files its
// include: globs name (empty, beyond its own protocols), and a value for
// every "${VAR}" without a default (the docs use them for secrets).
func provideReferences(t *testing.T, dir, body string) {
	t.Helper()
	write := func(rel, content string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range bodyRefPattern.FindAllStringSubmatch(body, -1) {
		if m[1] == "file" {
			write(m[2], "example")
		} else {
			write(m[2]+"/index.html", "example")
		}
	}
	var top struct {
		Include []string       `yaml:"include"`
		Vars    map[string]any `yaml:"vars"`
	}
	_ = yaml.Unmarshal([]byte(body), &top)
	for _, pattern := range top.Include {
		write(strings.NewReplacer("**", "x", "*", "x", "?", "x").Replace(pattern), "")
	}
	for _, m := range envRefPattern.FindAllStringSubmatch(body, -1) {
		if _, declared := top.Vars[m[1]]; !declared {
			if _, set := os.LookupEnv(m[1]); !set {
				t.Setenv(m[1], "example")
			}
		}
	}
}

func suggestion(k UnknownKey) string {
	if k.Suggestion == "" {
		return ""
	}
	return fmt.Sprintf(" (did you mean %q?)", k.Suggestion)
}
