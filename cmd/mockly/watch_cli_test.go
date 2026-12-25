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

// reloadGraceEnv, when set in the child, is its reloadGrace (a duration).
const reloadGraceEnv = "MOCKLY_TEST_RELOAD_GRACE"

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
	if grace := os.Getenv(reloadGraceEnv); grace != "" {
		d, err := time.ParseDuration(grace)
		if err != nil {
			t.Fatal(err)
		}
		reloadGrace = d
	}
	os.Exit(run(args, os.Stderr))
}

// childCLI is `mockly <args>` running as a child process.
type childCLI struct {
	t              *testing.T
	stdout, stderr string        // files the child's output goes to
	exited         chan struct{} // closed once the child has exited
	cmd            *exec.Cmd
}

func startChildCLI(t *testing.T, args ...string) *childCLI {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	logs := t.TempDir()
	p := &childCLI{t: t, stdout: filepath.Join(logs, "stdout"), stderr: filepath.Join(logs, "stderr"), exited: make(chan struct{})}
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
	p.cmd = cmd
	go func() {
		defer close(p.exited)
		_ = cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-p.exited
	})
	return p
}

// waitFor waits until the child has printed one of want (to stdout or
// stderr). It reports false if the child exited without doing so.
func (p *childCLI) waitFor(want ...string) bool {
	p.t.Helper()
	deadline := time.Now().Add(2 * time.Minute) // generous: it starts a process, and CI machines stall
	for {
		exited := false
		select {
		case <-p.exited:
			exited = true // and what it printed is all there is
		default:
		}
		printed := readFile(p.t, p.stdout) + readFile(p.t, p.stderr)
		for _, w := range want {
			if strings.Contains(printed, w) {
				return true
			}
		}
		if exited {
			return false
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("mockly never printed %q\nstdout: %s\nstderr: %s", want, readFile(p.t, p.stdout), readFile(p.t, p.stderr))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitForCount waits until the child has printed want n times (stdout and
// stderr together).
func (p *childCLI) waitForCount(want string, n int) {
	p.t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		printed := readFile(p.t, p.stdout) + readFile(p.t, p.stderr)
		if strings.Count(printed, want) >= n {
			return
		}
		select {
		case <-p.exited:
			p.t.Fatalf("mockly exited before printing %q %d times\nstdout: %s\nstderr: %s", want, n, readFile(p.t, p.stdout), readFile(p.t, p.stderr))
		default:
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("mockly printed %q fewer than %d times\nstdout: %s\nstderr: %s", want, n, readFile(p.t, p.stdout), readFile(p.t, p.stderr))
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
		handOut(ports[i])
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
	// attempt reports false if mockly could not start because another
	// process took one of the ports first: they are only known to be free
	// before it starts.
	attempt := func(t *testing.T, frozen bool) bool {
		ports := freePorts(t, 2)
		f := newPackFixture(t, fmt.Sprintf("mockly:\n  ui: {enabled: false}\n  api: {port: %d}\npacks:\n  - ref: HOST/team/api:1.0.0\n", ports[0]))
		f.publishConfig("team/api:1.0.0", testHTTP(fmt.Sprint(ports[1]), "api GET /x"))
		f.mustRun(fetchCmd)

		args := []string{"--config", f.cfgPath, "start", "--watch"}
		if frozen {
			args = append(args, "--frozen-lockfile")
		}
		p := startChildCLI(t, args...)
		ok := p.waitFor("Watching config")
		if ok {
			entrypoint := cachedEntrypoint(t)
			writeTestFile(t, entrypoint, readFile(t, entrypoint)+"# tampered\n")
			writeTestFile(t, f.cfgPath, readFile(t, f.cfgPath)+"# edited\n")
			// Whichever way the reload goes.
			ok = p.waitFor("error: config reload", "Config reloaded")
		}
		stdout, stderr := readFile(t, p.stdout), readFile(t, p.stderr)
		if !ok {
			if strings.Contains(stderr, "address already in use") || strings.Contains(stderr, "Only one usage of each socket address") {
				return false
			}
			t.Fatalf("mockly exited early\nstdout: %s\nstderr: %s", stdout, stderr)
		}
		refused := strings.Contains(stderr, "error: config reload failed, keeping previous config:") && strings.Contains(stderr, "is not what mockly.lock pins as")
		applied := strings.Contains(stdout, "Config reloaded")
		if frozen && (!refused || applied) {
			t.Fatalf("after a --frozen-lockfile start, a reload over a tampered cache was not refused\nstdout: %s\nstderr: %s", stdout, stderr)
		}
		if !frozen && (refused || !applied) {
			t.Fatalf("after a plain start, a reload over a modified cache was not applied\nstdout: %s\nstderr: %s", stdout, stderr)
		}
		return true
	}
	for _, frozen := range []bool{true, false} {
		t.Run(fmt.Sprintf("frozen=%v", frozen), func(t *testing.T) {
			for try := 1; !attempt(t, frozen); try++ {
				if try == 5 {
					t.Fatal("no free ports for mockly to start on, five times in a row")
				}
			}
		})
	}
}
