package pack_test

import (
	"os"
	"path/filepath"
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
	}
	for _, y := range bad {
		dir := writePackDir(t, y)
		if _, err := pack.LoadPackFile(dir); err == nil {
			t.Errorf("expected validation error for pack.yaml:\n%s", y)
		}
	}
}
