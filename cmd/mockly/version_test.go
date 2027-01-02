package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestVersionFlag checks `mockly --version` prints the build's version: CI
// compares it with what the Go toolchain stamped into the released binary.
func TestVersionFlag(t *testing.T) {
	prev := pack.MocklyVersion
	pack.MocklyVersion = "v1.2.3"
	t.Cleanup(func() { pack.MocklyVersion = prev })

	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"--version"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != "mockly version v1.2.3" {
		t.Errorf("--version printed %q", got)
	}
}
