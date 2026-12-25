package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cliArgsEnv, when set, turns this test binary into the mockly CLI itself:
// see TestRunAsCLI.
const cliArgsEnv = "MOCKLY_TEST_CLI_ARGS"

// TestRunAsCLI is not a test: started with cliArgsEnv set (a JSON list of
// arguments) it runs the real CLI and exits with its exit code. It lets a
// test run `mockly start` — which only ends on a signal — as a child
// process it can kill, with everything the real command wires up.
func TestRunAsCLI(t *testing.T) {
	raw := os.Getenv(cliArgsEnv)
	if raw == "" {
		t.Skip("only runs as the child process of another test")
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatal(err)
	}
	os.Exit(run(args, os.Stderr))
}

// cliProcess is `mockly <args>` running as a child process.
type cliProcess struct {
	t              *testing.T
	stdout, stderr string // files the child's output goes to
}

func startCLI(t *testing.T, args ...string) *cliProcess {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	logs := t.TempDir()
	p := &cliProcess{t: t, stdout: filepath.Join(logs, "stdout"), stderr: filepath.Join(logs, "stderr")}
	stdout, err := os.Create(p.stdout)
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close() //nolint:errcheck
	stderr, err := os.Create(p.stderr)
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close() //nolint:errcheck

	cmd := exec.Command(os.Args[0], "-test.run=^TestRunAsCLI$") // #nosec G204 -- this test binary
	cmd.Env = append(os.Environ(), cliArgsEnv+"="+string(raw))
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return p
}

// waitFor waits until the child has printed want to the given file.
func (p *cliProcess) waitFor(file, want string) {
	p.t.Helper()
	deadline := time.Now().Add(2 * time.Minute) // generous: it starts a process, and CI machines stall
	for !strings.Contains(readFile(p.t, file), want) {
		if time.Now().After(deadline) {
			p.t.Fatalf("mockly never printed %q\nstdout: %s\nstderr: %s", want, readFile(p.t, p.stdout), readFile(p.t, p.stderr))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// freePorts returns n TCP ports nothing listens on right now.
func freePorts(t *testing.T, n int) []int {
	t.Helper()
	ports := make([]int, n)
	for i := range ports {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close() //nolint:errcheck
		ports[i] = l.Addr().(*net.TCPAddr).Port
	}
	return ports
}

// TestStartWatchKeepsFrozenLockfile runs the real `mockly start --watch`,
// with and without --frozen-lockfile, and checks that the flag reaches the
// watcher's reloads: after a frozen start, a reload re-verifies the cached
// pack against mockly.lock and refuses a tampered one; after a plain start
// it does not (see TestWatchReloadAfterFrozenStartStaysFrozen for the
// reload itself). The flag travels startCmd -> runServers -> watchConfig;
// dropping it at any of the three is caught here.
func TestStartWatchKeepsFrozenLockfile(t *testing.T) {
	for _, frozen := range []bool{true, false} {
		t.Run(fmt.Sprintf("frozen=%v", frozen), func(t *testing.T) {
			ports := freePorts(t, 2)
			f := newPackFixture(t, fmt.Sprintf("mockly:\n  ui: {enabled: false}\n  api: {port: %d}\npacks:\n  - ref: HOST/team/api:1.0.0\n", ports[0]))
			f.publishConfig("team/api:1.0.0", testHTTP(fmt.Sprint(ports[1]), "api GET /x"))
			f.mustRun(fetchCmd)

			args := []string{"--config", f.cfgPath, "start", "--watch"}
			if frozen {
				args = append(args, "--frozen-lockfile")
			}
			p := startCLI(t, args...)
			p.waitFor(p.stdout, "Watching config")

			entrypoint := cachedEntrypoint(t)
			writeTestFile(t, entrypoint, readFile(t, entrypoint)+"# tampered\n")
			writeTestFile(t, f.cfgPath, readFile(t, f.cfgPath)+"# edited\n")
			if frozen {
				p.waitFor(p.stderr, "error: config reload failed, keeping previous config:")
				if stderr := readFile(t, p.stderr); !strings.Contains(stderr, "is not what mockly.lock pins as") {
					t.Fatalf("stderr = %q, want the tampered pack refused", stderr)
				}
				if stdout := readFile(t, p.stdout); strings.Contains(stdout, "Config reloaded") {
					t.Fatalf("stdout = %q: a reload was applied over a tampered cache after a --frozen-lockfile start", stdout)
				}
			} else {
				p.waitFor(p.stdout, "Config reloaded")
			}
		})
	}
}
