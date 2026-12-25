package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestConfigValidateFrozenLockfile is the regression test for `mockly config
// validate` having no frozen mode: a config whose cached pack had been
// tampered with (or whose lock was stale) validated, and `mockly start
// --frozen-lockfile` then refused it.
func TestConfigValidateFrozenLockfile(t *testing.T) {
	f := newPackFixture(t, testHTTP("8080", "mine GET /mine")+"packs:\n  - ref: HOST/team/api:^1.0.0\n    path_prefix: /api\n")
	f.publish("team/api:1.0.0", "/x")
	f.publish("team/api:2.0.0", "/x")
	validate := func(args ...string) (string, error) {
		t.Helper()
		var err error
		stdout, _ := captureOutput(t, func() { err = f.run(configValidateCmd, append(args, f.cfgPath)...) })
		return stdout, err
	}
	// Whatever it finds, validation is offline and read-only.
	untouched := func(step, lock string) {
		t.Helper()
		if n := f.requests.Load(); n != 0 {
			t.Fatalf("%s: validate made %d registry request(s)", step, n)
		}
		got := ""
		if _, err := os.Stat(f.lockPath); err == nil {
			got = readFile(t, f.lockPath)
		}
		if got != lock {
			t.Fatalf("%s: validate changed mockly.lock:\n%s", step, got)
		}
	}

	// No mockly.lock: frozen says so (plain validation says "not pinned").
	_, err := validate("--frozen-lockfile")
	if err == nil || !strings.Contains(err.Error(), pack.LockFileName) || strings.Contains(err.Error(), "cannot validate") {
		t.Fatalf("no lock: err = %v, want the missing %s reported as start --frozen-lockfile reports it", err, pack.LockFileName)
	}
	if startErr := f.run(startCmd, "--frozen-lockfile"); startErr == nil || !strings.HasSuffix(err.Error(), startErr.Error()) {
		t.Fatalf("no lock: validate says %q, start --frozen-lockfile says %q", err, startErr)
	}
	untouched("no lock", "")

	f.mustRun(fetchCmd)
	lock := readFile(t, f.lockPath)
	f.requests.Store(0)

	// In sync and intact: valid, both ways.
	for _, args := range [][]string{nil, {"--frozen-lockfile"}} {
		stdout, err := validate(args...)
		if err != nil || !strings.Contains(stdout, "valid") || !strings.Contains(stdout, "with pack "+f.host+"/team/api:1.0.0") {
			t.Fatalf("validate %v: err = %v, stdout = %q", args, err, stdout)
		}
	}
	untouched("in sync", lock)

	// A cached pack that is no longer what the lock pins: only the frozen
	// validation notices, exactly as only a frozen start does.
	entrypoint := cachedEntrypoint(t)
	original := readFile(t, entrypoint)
	writeTestFile(t, entrypoint, strings.ReplaceAll(original, "status: 200", "status: 418"))
	if _, err := validate(); err != nil {
		t.Fatalf("plain validate of a tampered cache: %v (it does not verify the cache; if it now does, this test needs to say so)", err)
	}
	_, err = validate("--frozen-lockfile")
	if err == nil || !strings.Contains(err.Error(), "team/api:1.0.0") || !strings.Contains(err.Error(), "is not what mockly.lock pins as") || !strings.Contains(err.Error(), "mockly cache clean") {
		t.Fatalf("tampered cache: err = %v, want the pack named, \"is not what mockly.lock pins as\" and `mockly cache clean` suggested", err)
	}
	if _, startErr := f.start(pack.InstallOptions{Mode: pack.ModeFrozen}); startErr == nil || !strings.HasSuffix(err.Error(), startErr.Error()) {
		t.Fatalf("tampered cache: validate says %q, a frozen start says %q", err, startErr)
	}
	untouched("tampered cache", lock)
	writeTestFile(t, entrypoint, original)
	if _, err := validate("--frozen-lockfile"); err != nil {
		t.Fatalf("after restoring the cache: %v", err)
	}

	// Pinned but not cached: a frozen start would download it; validation
	// never does, frozen or not.
	wipeCache(t)
	_, err = validate("--frozen-lockfile")
	if err == nil || !strings.Contains(err.Error(), "cannot validate") || !strings.Contains(err.Error(), "is not in the local cache") || !strings.Contains(err.Error(), "mockly fetch") {
		t.Fatalf("uncached pack: err = %v, want \"cannot validate ... is not in the local cache ... mockly fetch\"", err)
	}
	untouched("uncached", lock)

	// A lock that packs: has moved away from.
	writeTestFile(t, f.cfgPath, "packs:\n  - ref: "+f.host+"/team/api:^2.0.0\n")
	_, err = validate("--frozen-lockfile")
	if err == nil || !strings.Contains(err.Error(), pack.LockFileName) || !strings.Contains(err.Error(), "team/api") || strings.Contains(err.Error(), "cannot validate") {
		t.Fatalf("stale lock: err = %v, want a stale-lock error naming team/api", err)
	}
	if startErr := f.run(startCmd, "--frozen-lockfile"); startErr == nil || !strings.HasSuffix(err.Error(), startErr.Error()) {
		t.Fatalf("stale lock: validate says %q, start --frozen-lockfile says %q", err, startErr)
	}
	untouched("stale lock", lock)
}

// TestStartRefusesAMissingExplicitConfig is the regression test for `mockly
// start -c typo.yaml` starting with the built-in defaults: the loader reads
// a missing file as an empty config.
func TestStartRefusesAMissingExplicitConfig(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "typo.yaml")
	for name, args := range map[string][]string{
		"-c":                         {"start", "-c", missing},
		"--config":                   {"start", "--config", missing},
		"--config=":                  {"--config=" + missing, "start"},
		"with --frozen-lockfile":     {"start", "-c", missing, "--frozen-lockfile"},
		"with --watch":               {"start", "-c", missing, "--watch"},
		"a directory that is absent": {"start", "-c", filepath.Join(filepath.Dir(missing), "no-such-dir") + string(filepath.Separator)},
	} {
		t.Run(name, func(t *testing.T) {
			root := newRootCmd()
			root.SetArgs(args)
			done := make(chan error, 1)
			go func() { done <- root.Execute() }()
			select {
			case err := <-done:
				if err == nil || !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), "config \"") {
					t.Fatalf("err = %v, want the missing config reported", err)
				}
				var usage *usageError
				if errors.As(err, &usage) {
					t.Fatalf("err = %v is a usage error; a missing file is an ordinary failure", err)
				}
			case <-time.After(10 * time.Second):
				// Deliberately leaves the servers running: the test has
				// failed, and there is no handle to stop them with.
				t.Fatal("mockly start did not fail: it is serving the defaults instead of the config it was given")
			}
		})
	}
}

// TestMissingConfigIsOnlyAnErrorWhenItWasNamed pins the rule down on both
// sides: without -c/--config a missing mockly.yaml still means "the
// defaults"; with it — even spelling out the default path — it is an error.
func TestMissingConfigIsOnlyAnErrorWhenItWasNamed(t *testing.T) {
	t.Chdir(t.TempDir()) // no mockly.yaml here
	startWith := func(args ...string) error {
		t.Helper()
		cmd, rest, err := newRootCmd().Find(append([]string{"start"}, args...))
		if err != nil || cmd.Name() != "start" {
			t.Fatalf("Find: %v, %v", cmd, err)
		}
		if err := cmd.ParseFlags(rest); err != nil {
			t.Fatal(err)
		}
		return requireExplicitConfig(cmd)
	}

	if err := startWith(); err != nil {
		t.Fatalf("no -c, no mockly.yaml: %v, want no error (mockly starts with its defaults)", err)
	}
	if err := startWith("--frozen-lockfile"); err != nil {
		t.Fatalf("no -c, no mockly.yaml, --frozen-lockfile: %v, want no error", err)
	}
	// ... and the defaults are what gets loaded.
	proj, err := loadEffectiveProject(t.Context(), cfgFile, pack.InstallOptions{Mode: pack.ModeFrozen})
	if err != nil || proj.cfg.Mockly.API.Port == 0 || len(proj.specs) != 0 {
		t.Fatalf("loading the absent default config: proj = %+v, err = %v, want the defaults", proj, err)
	}

	if err := startWith("-c", "mockly.yaml"); err == nil || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("-c mockly.yaml, no mockly.yaml: err = %v, want it reported missing", err)
	}
	writeTestFile(t, "mockly.yaml", testHTTP("8080", "a GET /a"))
	if err := startWith("-c", "mockly.yaml"); err != nil {
		t.Fatalf("-c mockly.yaml, present: %v", err)
	}
	if err := os.Mkdir("conf.d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := startWith("-c", "conf.d"); err != nil {
		t.Fatalf("-c <existing directory>: %v", err)
	}

	// config validate has always required its file, named or not.
	for _, args := range [][]string{{"config", "validate"}, {"config", "validate", "-c", "typo.yaml"}, {"config", "validate", "typo.yaml"}, {"config", "validate", "--frozen-lockfile", "typo.yaml"}} {
		if err := os.Remove("mockly.yaml"); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		code, _, stderr := runCLI(t, args...)
		if code != 1 || !strings.Contains(stderr, "no such file") && !strings.Contains(stderr, "cannot find") {
			t.Errorf("%v: code = %d, stderr = %q, want the missing config reported", args, code, stderr)
		}
	}
}
