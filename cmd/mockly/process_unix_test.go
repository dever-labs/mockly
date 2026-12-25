//go:build !windows

package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// cliProcess is the mockly CLI running as a real process (the test binary
// re-executed; see TestMain), so it gets real signals and has a real exit
// status.
type cliProcess struct {
	t      *testing.T
	cmd    *exec.Cmd
	stderr *lockedBuffer
	done   chan error
}

func startCLI(t *testing.T, env []string, args ...string) *cliProcess {
	t.Helper()
	p := &cliProcess{t: t, stderr: &lockedBuffer{}, done: make(chan error, 1)}
	p.cmd = exec.Command(os.Args[0], args...)
	p.cmd.Env = append(append(os.Environ(), runCLIEnv+"=1"), env...)
	p.cmd.Stderr = p.stderr
	p.cmd.Stdout = p.stderr
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.done <- p.cmd.Wait() }()
	t.Cleanup(func() {
		p.cmd.Process.Kill() //nolint:errcheck,gosec // if it is still there
	})
	return p
}

// exit waits for the process to end and returns its exit status and how
// long that took; it fails the test if the process outlives timeout.
func (p *cliProcess) exit(timeout time.Duration) (code int, took time.Duration) {
	p.t.Helper()
	start := time.Now()
	select {
	case err := <-p.done:
		took = time.Since(start)
		var ee *exec.ExitError
		switch {
		case err == nil:
			return 0, took
		case errors.As(err, &ee):
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				p.t.Fatalf("the process was killed by %s:\n%s", ws.Signal(), p.stderr.String())
			}
			return ee.ExitCode(), took
		}
		p.t.Fatalf("waiting for the process: %v", err)
	case <-time.After(timeout):
		p.t.Fatalf("the process was still running after %s:\n%s", timeout, p.stderr.String())
	}
	return 0, 0
}

func (p *cliProcess) signal(sig syscall.Signal) {
	p.t.Helper()
	if err := p.cmd.Process.Signal(sig); err != nil {
		p.t.Fatal(err)
	}
}

// logField waits for a JSON log line with the given msg and returns its
// field.
func (p *cliProcess) logField(msg, field string) string {
	p.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		for _, line := range strings.Split(p.stderr.String(), "\n") {
			var entry map[string]any
			if json.Unmarshal([]byte(line), &entry) == nil && entry["msg"] == msg {
				v, _ := entry[field].(string)
				return v
			}
		}
		select {
		case err := <-p.done:
			p.t.Fatalf("the process exited (%v) before logging %q:\n%s", err, msg, p.stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("no %q log line:\n%s", msg, p.stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestPublishCleansUpWhenInterrupted is the regression test for Ctrl-C
// during `mockly publish <dir>` leaving the build it made in the temporary
// directory (mockly-publish-*/pack.tar.gz), every time.
func TestPublishCleansUpWhenInterrupted(t *testing.T) {
	// A registry that takes the upload and never answers.
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) //nolint:errcheck,gosec
		select {
		case arrived <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	host := strings.TrimPrefix(srv.URL, "http://")
	tmp := t.TempDir()

	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		p := startCLI(t, []string{"TMPDIR=" + tmp, "MOCKLY_CACHE_DIR=" + t.TempDir(), pack.TokenEnvVar(host) + "=t"},
			"publish", writePackSource(t), "-t", host+"/team/api:1.0.0")
		select {
		case <-arrived:
		case <-time.After(15 * time.Second):
			t.Fatalf("the upload never reached the registry:\n%s", p.stderr.String())
		}
		if builds, _ := filepath.Glob(filepath.Join(tmp, "mockly-publish-*", "pack.tar.gz")); len(builds) != 1 {
			t.Fatalf("test premise: the build is not in the temporary directory: %v", builds)
		}
		p.signal(sig)
		code, took := p.exit(10 * time.Second)
		if code == 0 || took > 5*time.Second {
			t.Fatalf("%s during an upload: exit %d after %s; want a prompt, non-zero exit\n%s", sig, code, took, p.stderr.String())
		}
		if !strings.Contains(p.stderr.String(), "interrupted") || !strings.Contains(p.stderr.String(), "was not published") {
			t.Errorf("%s: the error doesn't say what happened:\n%s", sig, p.stderr.String())
		}
		left, _ := filepath.Glob(filepath.Join(tmp, "mockly-*"))
		if len(left) != 0 {
			t.Fatalf("%s during an upload left %v in the temporary directory", sig, left)
		}
	}
}
