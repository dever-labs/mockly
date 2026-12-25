package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// TestFailingCommandPrintsItsErrorOnce is the regression test for every
// failing command printing its error twice with the full usage text in
// between (cobra's "Error: ..." + usage, then main's own print).
func TestFailingCommandPrintsItsErrorOnce(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.yaml")
	run1 := func(args ...string) (code int, stdout, stderr string) {
		var buf bytes.Buffer
		out, direct := captureOutput(t, func() { code = run(args, &buf) })
		return code, out, direct + buf.String()
	}

	// An ordinary failure: the error, once, and no usage text.
	code, stdout, stderr := run1("config", "validate", missing)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if strings.Count(stderr, "Error: ") != 1 || strings.Count(stderr, "no such file") != 1 || !strings.HasPrefix(stderr, "Error: ") || strings.Count(stderr, "\n") != 1 {
		t.Fatalf("stderr = %q, want exactly one \"Error: ...\" line", stderr)
	}
	if strings.Contains(stderr+stdout, "Usage:") || strings.Contains(stderr+stdout, "Flags:") {
		t.Fatalf("usage text printed for an ordinary failure:\n%s%s", stdout, stderr)
	}

	// Mistakes in the invocation: the error once, then the usage of the
	// command that was meant.
	for name, args := range map[string][]string{
		"unknown flag":       {"config", "validate", "--nope"},
		"too many arguments": {"config", "validate", "a.yaml", "b.yaml"},
		"missing argument":   {"pack"},
		"bad flag value":     {"start", "--api-port", "abc"},
	} {
		code, stdout, stderr := run1(args...)
		if code != 1 {
			t.Errorf("%s: exit code = %d, want 1", name, code)
		}
		if strings.Count(stderr, "Error: ") != 1 || !strings.HasPrefix(stderr, "Error: ") {
			t.Errorf("%s: stderr = %q, want one error line first", name, stderr)
		}
		if strings.Count(stderr, "Usage:") != 1 || !strings.Contains(stderr, "mockly "+args[0]) || stdout != "" {
			t.Errorf("%s: want the usage text once, on stderr; stdout = %q stderr = %q", name, stdout, stderr)
		}
	}

	// An unknown command: one line, pointing at --help.
	code, _, stderr = run1("frobnicate")
	if code != 1 || strings.Count(stderr, "Error: ") != 1 || !strings.Contains(stderr, `unknown command "frobnicate"`) {
		t.Fatalf("unknown command: code = %d, stderr = %q", code, stderr)
	}

	// Success and --help are untouched.
	valid := filepath.Join(t.TempDir(), "mockly.yaml")
	writeTestFile(t, valid, testHTTP("8080", "a GET /a"))
	if code, stdout, stderr := run1("config", "validate", valid); code != 0 || stderr != "" || !strings.Contains(stdout, "valid") {
		t.Fatalf("success: code = %d, stdout = %q, stderr = %q", code, stdout, stderr)
	}
	if code, stdout, stderr := run1("pack", "--help"); code != 0 || stderr != "" || !strings.Contains(stdout, "Usage:") {
		t.Fatalf("--help: code = %d, stdout = %q, stderr = %q", code, stdout, stderr)
	}
}
