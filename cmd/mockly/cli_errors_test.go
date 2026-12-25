package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFailingCommandPrintsItsErrorOnce is the regression test for every
// failing command printing its error twice with the full usage text in
// between (cobra's "Error: ..." + usage, then main's own print).
func TestFailingCommandPrintsItsErrorOnce(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.yaml")
	// The OS's own wording for a missing file: "no such file or directory"
	// on Unix, "The system cannot find the file specified." on Windows.
	_, statErr := os.Stat(missing)
	notFound := errors.Unwrap(statErr)
	if notFound == nil {
		t.Fatalf("os.Stat(%s) = %v, want a *PathError", missing, statErr)
	}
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
	if strings.Count(stderr, "Error: ") != 1 || strings.Count(stderr, notFound.Error()) != 1 || !strings.HasPrefix(stderr, "Error: ") || strings.Count(stderr, "\n") != 1 {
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

// runCLI runs the whole CLI as main does and returns its exit code, stdout,
// and everything it put on stderr.
func runCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var buf bytes.Buffer
	out, direct := captureOutput(t, func() { code = run(args, &buf) })
	return code, out, direct + buf.String()
}

// TestUsageMistakesFoundByACommandShowItsUsage is the regression test for
// the usage text going missing for the mistakes a command finds in its own
// RunE (flags that belong together, a value our code rejects): only what
// cobra itself rejects was still shown with the usage.
func TestUsageMistakesFoundByACommandShowItsUsage(t *testing.T) {
	dir := t.TempDir()
	withPacks := filepath.Join(dir, "with-packs.yaml")
	writeTestFile(t, withPacks, "packs:\n  - ref: reg.example/team/api:1.0.0\n")
	for name, tc := range map[string]struct {
		args    []string
		wantErr string
		usage   string
	}{
		"pack without -t":                 {[]string{"pack", dir}, "-t/--tag is required", "mockly pack <source-dir> [flags]"},
		"pack with a bad -t":              {[]string{"pack", dir, "-t", "not a ref"}, "not a ref", "mockly pack <source-dir> [flags]"},
		"pack -t with a fragment":         {[]string{"pack", dir, "-t", "reg.example/team/api:1.0.0#m"}, "#mock-id", "mockly pack <source-dir> [flags]"},
		"new from an unknown":             {[]string{"new", filepath.Join(dir, "p"), "--from-preset", "no-such-preset"}, "no-such-preset", "mockly new <dir> [flags]"},
		"fault half a delay range":        {[]string{"fault", "set", "--delay-min", "1s"}, "--delay-min and --delay-max must be set together", "mockly fault set [flags]"},
		"fault bad --delay":               {[]string{"fault", "set", "--delay", "abc"}, "time: invalid duration", "mockly fault set [flags]"},
		"fault bad --delay-max":           {[]string{"fault", "set", "--delay-min", "1s", "--delay-max", "abc"}, "time: invalid duration", "mockly fault set [flags]"},
		"add http bad --status":           {[]string{"add", "http", "--status", "abc"}, `invalid status code "abc"`, "mockly add http [flags]"},
		"add http bad --delay":            {[]string{"add", "http", "--delay", "abc"}, "time: invalid duration", "mockly add http [flags]"},
		"add page without a source":       {[]string{"add", "page"}, "exactly one of --file or --dir is required", "mockly add page [flags]"},
		"fetch --save without refs":       {[]string{"fetch", "--save"}, "--save needs at least one <ref>", "mockly fetch [<ref> ...] [flags]"},
		"update a bad ref":                {[]string{"-c", withPacks, "update", "not a ref"}, "not a ref", "mockly update [<ref> ...] [flags]"},
		"fetch a bad ref":                 {[]string{"-c", filepath.Join(dir, "mockly.yaml"), "fetch", "not a ref"}, "not a ref", "mockly fetch [<ref> ...] [flags]"},
		"auth login without a credential": {[]string{"auth", "login", "reg.example"}, "give exactly one of --token-stdin, --token or --credential-helper", "mockly auth login <host> [flags]"},
		"auth login with two":             {[]string{"auth", "login", "reg.example", "--token", "a", "--token-stdin"}, "give exactly one of", "mockly auth login <host> [flags]"},
		"publish a directory without -t":  {[]string{"publish", dir}, "needs -t <host/namespace/name:version>", "mockly publish <ref | tarball | source-dir> [flags]"},
		"publish -t with a range":         {[]string{"publish", dir, "-t", "reg.example/team/api:^1.0.0"}, "must pin an exact version", "mockly publish <ref | tarball | source-dir> [flags]"},
		"publish a ref with -t":           {[]string{"publish", "reg.example/team/api:1.0.0", "-t", "reg.example/team/api:1.0.0"}, "-t is only used with a tarball path or source directory", "mockly publish <ref | tarball | source-dir> [flags]"},
		"publish a range":                 {[]string{"publish", "reg.example/team/api:^1.0.0"}, "must pin an exact version", "mockly publish <ref | tarball | source-dir> [flags]"},
	} {
		t.Run(name, func(t *testing.T) {
			code, stdout, stderr := runCLI(t, tc.args...)
			if code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
			if strings.Count(stderr, "Error: ") != 1 || !strings.HasPrefix(stderr, "Error: ") || strings.Count(stderr, tc.wantErr) != 1 {
				t.Errorf("stderr = %q, want one \"Error: ...\" line first, saying %q once", stderr, tc.wantErr)
			}
			if strings.Count(stderr, "Usage:") != 1 || !strings.Contains(stderr, "Usage:\n  "+tc.usage) || stdout != "" {
				t.Errorf("want the usage of %q once, on stderr; stdout = %q stderr = %q", tc.usage, stdout, stderr)
			}
		})
	}
}

// TestUnknownCommandPointsAtHelp is the regression test for an unknown
// command losing its "Run 'mockly --help' for usage." line.
func TestUnknownCommandPointsAtHelp(t *testing.T) {
	code, stdout, stderr := runCLI(t, "frobnicate")
	want := "Error: unknown command \"frobnicate\" for \"mockly\"\nRun 'mockly --help' for usage.\n"
	if code != 1 || stdout != "" || stderr != want {
		t.Fatalf("code = %d, stdout = %q, stderr = %q, want %q", code, stdout, stderr, want)
	}
	// A near miss keeps cobra's suggestion, and still gets the pointer.
	code, _, stderr = runCLI(t, "statu")
	if code != 1 || strings.Count(stderr, "Error: ") != 1 || !strings.Contains(stderr, "Did you mean this?") || !strings.HasSuffix(stderr, "Run 'mockly --help' for usage.\n") {
		t.Fatalf("near miss: code = %d, stderr = %q", code, stderr)
	}
	// The pointer is for commands that do not exist only: a failing command
	// and a usage mistake do not get it.
	for _, args := range [][]string{
		{"config", "validate", filepath.Join(t.TempDir(), "nope.yaml")},
		{"config", "validate", "--nope"},
	} {
		if _, _, stderr := runCLI(t, args...); strings.Contains(stderr, "--help' for usage") {
			t.Errorf("%v: stderr = %q, want no pointer at --help", args, stderr)
		}
	}
}
