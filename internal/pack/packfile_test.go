package pack_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

func writePackDir(t *testing.T, packYAML string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, pack.PackFileName), []byte(packYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLoadPackFile(t *testing.T) {
	dir := writePackDir(t, `
description: Mock of the internal Payments API v2
license: MIT
tags: [payments, internal]
owner: payments-team
include:
  - fixtures/**
  - certs/server.crt
`)
	pf, err := pack.LoadPackFile(dir)
	if err != nil {
		t.Fatalf("LoadPackFile: %v", err)
	}
	if pf.Description == "" || pf.License != "MIT" || len(pf.Tags) != 2 || pf.Owner != "payments-team" {
		t.Errorf("unexpected pack file: %+v", pf)
	}
	if got := pf.EntrypointOrDefault(); got != pack.DefaultEntrypoint {
		t.Errorf("EntrypointOrDefault = %q, want %q", got, pack.DefaultEntrypoint)
	}
	if len(pf.Include) != 2 {
		t.Errorf("Include = %v, want 2 entries", pf.Include)
	}
}

func TestLoadPackFileMissing(t *testing.T) {
	if _, err := pack.LoadPackFile(t.TempDir()); err == nil {
		t.Fatal("expected error for missing pack.yaml")
	}
}

func TestLoadPackFileCustomEntrypoint(t *testing.T) {
	dir := writePackDir(t, "entrypoint: custom.yaml\n")
	pf, err := pack.LoadPackFile(dir)
	if err != nil {
		t.Fatalf("LoadPackFile: %v", err)
	}
	if pf.EntrypointOrDefault() != "custom.yaml" {
		t.Errorf("entrypoint = %q, want custom.yaml", pf.EntrypointOrDefault())
	}
}

func TestPackFileValidateRejectsEscapes(t *testing.T) {
	bad := []string{
		"entrypoint: /etc/passwd\n",
		"entrypoint: ../outside.yaml\n",
		"include: ['../../secrets/**']\n",
		"include: ['/abs/path']\n",
		// Rejected on every OS, whichever one the pack is built on: each
		// is absolute, drive-anchored or climbing out on Windows.
		"entrypoint: '\\etc\\passwd'\n",
		"entrypoint: '..\\outside.yaml'\n",
		"entrypoint: 'sub\\..\\..\\outside.yaml'\n",
		"entrypoint: 'C:\\Windows\\win.ini'\n",
		"entrypoint: 'C:outside.yaml'\n",
		"entrypoint: '\\\\server\\share\\x.yaml'\n",
		"include: ['..\\secrets\\**']\n",
		"include: ['d:/data/**']\n",
		"include: ['\\\\?\\C:\\x']\n",
	}
	for _, y := range bad {
		dir := writePackDir(t, y)
		if _, err := pack.LoadPackFile(dir); err == nil {
			t.Errorf("expected validation error for pack.yaml:\n%s", y)
		}
	}
	// Still fine: relative paths inside the pack.
	for _, y := range []string{"entrypoint: sub/mockly.yaml\n", "include: ['bodies/**', './x.json', 'a/../b.json']\n"} {
		dir := writePackDir(t, y)
		if _, err := pack.LoadPackFile(dir); err != nil {
			t.Errorf("pack.yaml %q: %v", y, err)
		}
	}
}

// TestLoadPackFileRejectsMoreThanOneDocument is the regression test for
// pack.yaml being read up to its first "---" only: whatever followed —
// more metadata, an include list, a misspelt key — was dropped silently.
func TestLoadPackFileRejectsMoreThanOneDocument(t *testing.T) {
	for name, content := range map[string]string{
		"a second document":            "description: d\n---\ninclude:\n  - fixtures/**\n",
		"a second, invalid document":   "description: d\n---\nno-such-key: 1\n",
		"a second, unparseable one":    "description: d\n---\n: [\n",
		"an empty first document":      "---\n---\ndescription: d\n",
		"a trailing, empty document":   "description: d\n---\n",
		"three documents":              "description: a\n---\ndescription: b\n---\ndescription: c\n",
		"an explicit end, then a doc":  "description: d\n...\n---\nlicense: MIT\n",
		"a second document after CRLF": "description: d\r\n---\r\nlicense: MIT\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := pack.LoadPackFile(writePackDir(t, content))
			if err == nil || !strings.Contains(err.Error(), "more than one YAML document") || !strings.Contains(err.Error(), pack.PackFileName) {
				t.Fatalf("err = %v, want pack.yaml refused for having more than one YAML document", err)
			}
		})
	}

	// One document stays one document, however it is delimited.
	for name, content := range map[string]string{
		"plain":                    "description: d\n",
		"a comment, then a marker": "# just a comment\n---\ndescription: d\n",
		"a leading marker":         "---\ndescription: d\n",
		"an explicit end marker":   "description: d\n...\n",
		"both":                     "---\ndescription: d\n...\n",
		"a --- inside a string":    "description: |\n  above\n  ---\n  below\n",
		"empty":                    "",
		"comments only":            "# nothing yet\n",
	} {
		t.Run("single/"+name, func(t *testing.T) {
			if _, err := pack.LoadPackFile(writePackDir(t, content)); err != nil {
				t.Fatalf("a single-document pack.yaml was refused: %v", err)
			}
		})
	}
}
