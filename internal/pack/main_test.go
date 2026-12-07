package pack_test

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	// Client tests must never pick up the developer's real stored sessions.
	dir, err := os.MkdirTemp("", "mockly-pack-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("MOCKLY_SESSIONS_FILE", filepath.Join(dir, "sessions.json")) //nolint:errcheck,gosec
	code := m.Run()
	os.RemoveAll(dir) //nolint:errcheck,gosec
	os.Exit(code)
}
