package main

import (
	"os"
	"path/filepath"
	"testing"
)

// runCLIEnv makes the test binary behave as the mockly CLI itself (its
// arguments are the CLI's), so tests can run a command as a real process:
// with real signals, a real exit status, and its own environment.
const runCLIEnv = "MOCKLY_TEST_RUN_CLI"

func TestMain(m *testing.M) {
	if os.Getenv(runCLIEnv) == "1" {
		os.Exit(run(os.Args[1:], os.Stderr))
	}
	// Client tests must never pick up the developer's real stored sessions.
	dir, err := os.MkdirTemp("", "mockly-cmd-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("MOCKLY_SESSIONS_FILE", filepath.Join(dir, "sessions.json")) //nolint:errcheck,gosec
	code := m.Run()
	os.RemoveAll(dir) //nolint:errcheck,gosec
	os.Exit(code)
}
