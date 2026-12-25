//go:build !windows

package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// serveRegistry starts `mockly registry serve` as a process on a free port
// and returns it with the address it listens on.
func serveRegistry(t *testing.T, storage, extraConfig string, env ...string) (*cliProcess, string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "registry.yaml")
	writeTestFile(t, file, "listen: \"127.0.0.1:0\"\nstorage: "+storage+"\nlog_format: json\nmin_free_bytes: -1\ntokens:\n  - name: ci\n    env: PROCESS_TEST_TOKEN\n    publish: [\"*\"]\n"+extraConfig)
	p := startCLI(t, append([]string{"PROCESS_TEST_TOKEN=process-test-secret"}, env...), "registry", "serve", "--config", file)
	return p, p.logField("registry listening", "addr")
}

// TestRegistryServeExitsZeroOnSIGTERM runs the real server as a real process
// and stops it with a real SIGTERM in every state a rollout can find it in.
// It must exit 0, within the grace period, every time: an exit status other
// than 0 marks the rollout as failed, and a server that waits out its grace
// period (or longer) for one slow client makes every rollout slow.
func TestRegistryServeExitsZeroOnSIGTERM(t *testing.T) {
	bigTarball := func(t *testing.T, storage string) {
		t.Helper()
		dir := filepath.Join(storage, "v1", "packs", "team", "big", "1.0.0")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(dir, "manifest.json"), "{}")
		writeTestFile(t, filepath.Join(dir, "info.json"), "{}")
		f, err := os.Create(filepath.Join(dir, "pack.tar.gz"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()                                                             //nolint:errcheck
		if _, err := io.CopyN(f, rand.New(rand.NewSource(1)), 48<<20); err != nil { //nolint:gosec // test data
			t.Fatal(err)
		}
	}
	stopped := func(t *testing.T, p *cliProcess, within time.Duration) time.Duration {
		t.Helper()
		p.signal(syscall.SIGTERM)
		code, took := p.exit(within + 10*time.Second)
		if code != 0 {
			t.Fatalf("exit status %d after SIGTERM, want 0:\n%s", code, p.stderr.String())
		}
		if took > within {
			t.Fatalf("the server took %s to exit after SIGTERM, want at most %s:\n%s", took, within, p.stderr.String())
		}
		if !strings.Contains(p.stderr.String(), `"msg":"shutdown complete"`) {
			t.Errorf("no shutdown log line:\n%s", p.stderr.String())
		}
		if strings.Contains(p.stderr.String(), "Usage:") || strings.Contains(p.stderr.String(), "Error:") {
			t.Errorf("a shutdown printed an error or the usage text:\n%s", p.stderr.String())
		}
		return took
	}

	t.Run("idle", func(t *testing.T) {
		p, addr := serveRegistry(t, t.TempDir(), "shutdown_grace: 20s\n")
		client := &http.Client{Transport: &http.Transport{}}
		for range 3 { // leaves keep-alive connections open
			resp, err := client.Get("http://" + addr + "/healthz")
			if err != nil {
				t.Fatal(err)
			}
			io.Copy(io.Discard, resp.Body) //nolint:errcheck,gosec
			resp.Body.Close()              //nolint:errcheck,gosec
		}
		stopped(t, p, 3*time.Second)
	})

	t.Run("an upload in progress", func(t *testing.T) {
		storage := t.TempDir()
		p, addr := serveRegistry(t, storage, "shutdown_grace: 20s\n")
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close() //nolint:errcheck
		_, _ = fmt.Fprintf(conn, "PUT /v1/packs/team/api/1.0.0 HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer process-test-secret\r\nContent-Length: 1048576\r\n\r\n", addr)
		// The one-byte-every-while upload that used to hold a shutdown for
		// its whole grace period, and make it exit non-zero.
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(100 * time.Millisecond):
					if _, err := conn.Write([]byte("x")); err != nil {
						return
					}
				}
			}
		}()
		waitForFile(t, filepath.Join(storage, "_staging"))
		took := stopped(t, p, 5*time.Second)
		t.Logf("exited %s after SIGTERM with an upload in progress (grace period 20s)", took.Round(time.Millisecond))
		// The uploader was told to come back.
		conn.SetReadDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck,gosec
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil || resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
			t.Fatalf("the interrupted upload's answer: %v, %v; want 503 with Retry-After", resp, err)
		}
		if _, err := os.Stat(filepath.Join(storage, "v1")); !os.IsNotExist(err) {
			t.Fatalf("an interrupted upload was published: %v", err)
		}
	})

	t.Run("a slow download in progress", func(t *testing.T) {
		storage := t.TempDir()
		bigTarball(t, storage)
		p, addr := serveRegistry(t, storage, "shutdown_grace: 1s\n")
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close() //nolint:errcheck
		_, _ = fmt.Fprintf(conn, "GET /v1/packs/team/big/1.0.0/pack.tar.gz HTTP/1.1\r\nHost: %s\r\n\r\n", addr)
		// Read the head of the response, then stop reading.
		if _, err := io.ReadFull(conn, make([]byte, 4096)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
		took := stopped(t, p, 6*time.Second)
		if took < 900*time.Millisecond {
			t.Errorf("the server exited %s after SIGTERM: it did not give the download its 1s grace period", took)
		}
		if !strings.Contains(p.stderr.String(), "closed the connections still open after the grace period") {
			t.Errorf("no warning about the download that was cut off:\n%s", p.stderr.String())
		}
	})

	t.Run("a download that finishes within the grace period", func(t *testing.T) {
		storage := t.TempDir()
		bigTarball(t, storage)
		p, addr := serveRegistry(t, storage, "shutdown_grace: 20s\n")
		resp, err := http.Get("http://" + addr + "/v1/packs/team/big/1.0.0/pack.tar.gz")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close() //nolint:errcheck
		if _, err := io.ReadFull(resp.Body, make([]byte, 1<<20)); err != nil {
			t.Fatal(err)
		}
		p.signal(syscall.SIGTERM)
		time.Sleep(300 * time.Millisecond) // shutdown has begun; the download goes on
		n, err := io.Copy(io.Discard, resp.Body)
		if err != nil || n != (48<<20)-(1<<20) {
			t.Fatalf("the download in progress at SIGTERM: %d more bytes, %v; want all of it", n, err)
		}
		if code, took := p.exit(10 * time.Second); code != 0 || took > 5*time.Second {
			t.Fatalf("exit %d, %s after the download finished", code, took)
		}
		if strings.Contains(p.stderr.String(), "closed the connections still open") {
			t.Errorf("a download that finished was reported as cut off:\n%s", p.stderr.String())
		}
	})

	t.Run("a mirror pull in progress", func(t *testing.T) {
		// An upstream that has the pack and never finishes sending it.
		release := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/index.json"):
				io.WriteString(w, `{"schema_version":1,"name":"team/api","latest":"1.0.0","versions":[{"tag":"1.0.0","published_at":"2026-01-01T00:00:00Z","sha256":""}]}`) //nolint:errcheck,gosec
			case strings.HasSuffix(r.URL.Path, "/manifest.json"):
				io.WriteString(w, `{"schema_version":1,"name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{},"tarball":{"sha256":"`+strings.Repeat("a", 64)+`","size_bytes":1000000}}`) //nolint:errcheck,gosec
			case strings.HasSuffix(r.URL.Path, "/info.json"):
				io.WriteString(w, `{"schema_version":1,"name":"team/api","tag":"1.0.0"}`) //nolint:errcheck,gosec
			default:
				w.Header().Set("Content-Length", "1000000")
				w.Write(make([]byte, 1000)) //nolint:errcheck,gosec
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}
		}))
		defer upstream.Close()
		defer close(release)
		storage := t.TempDir()
		p, addr := serveRegistry(t, storage, "shutdown_grace: 20s\nupstream:\n  url: "+upstream.URL+"\n")
		got := make(chan int, 1)
		go func() {
			resp, err := http.Get("http://" + addr + "/v1/packs/team/api/1.0.0/pack.tar.gz")
			if err != nil {
				got <- 0
				return
			}
			resp.Body.Close() //nolint:errcheck,gosec
			got <- resp.StatusCode
		}()
		waitForFile(t, filepath.Join(storage, "_staging"))
		took := stopped(t, p, 5*time.Second)
		t.Logf("exited %s after SIGTERM with a mirror pull in progress (grace period 20s)", took.Round(time.Millisecond))
		select {
		case status := <-got:
			if status == http.StatusOK {
				t.Fatal("the reader of the interrupted pull got a 200")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the reader of the interrupted pull was left hanging")
		}
	})
}

// waitForFile waits until dir holds a non-empty file.
func waitForFile(t *testing.T, dir string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if fi, err := e.Info(); err == nil && fi.Size() > 0 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing arrived in %s", dir)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestRegistryServeReportsABadConfigAlone: a configuration that doesn't
// validate is reported as that — before, the log first announced "no tokens
// configured: the registry is read-only", as if the server were starting.
func TestRegistryServeReportsABadConfigAlone(t *testing.T) {
	file := filepath.Join(t.TempDir(), "registry.yaml")
	writeTestFile(t, file, "listen: \":5720\"\nmetrics_listen: \"0.0.0.0:5720\"\nstorage: "+t.TempDir()+"\n")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := registryServeCmd()
	var out lockedBuffer
	cmd.SetArgs([]string{"--config", file})
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.ExecuteContext(ctx)
	if err == nil || !strings.Contains(err.Error(), "metrics_listen") || !strings.Contains(err.Error(), "same address") {
		t.Fatalf("serve with metrics_listen on listen's address: err = %v", err)
	}
	if out.String() != "" {
		t.Fatalf("an invalid configuration logged something before being refused:\n%s", out.String())
	}
}
