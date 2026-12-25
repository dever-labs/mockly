package pack_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

const testIndexJSON = `{"schema_version":1,"name":"team/api","versions":[]}`

// clientFor returns a client that talks to srv whatever host a ref names, and
// authenticates with a fixed token.
func clientFor(srv *httptest.Server) *pack.Client {
	c := pack.NewClient()
	c.BaseURL = func(string) string { return srv.URL }
	c.Token = func(context.Context, string) (string, error) { return "s3cret", nil }
	return c
}

// TestClientHasNoOverallTimeout is the regression test for http.Client.Timeout
// (2 minutes) covering the whole body read, which made a large tarball
// unfetchable on a slow link. The phases that should be bounded still are.
func TestClientHasNoOverallTimeout(t *testing.T) {
	c := pack.NewClient()
	if c.HTTP.Timeout != 0 {
		t.Fatalf("http.Client.Timeout = %s, want none (it would cap the whole download)", c.HTTP.Timeout)
	}
	tr, ok := c.HTTP.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T", c.HTTP.Transport)
	}
	if tr.TLSHandshakeTimeout <= 0 || tr.ResponseHeaderTimeout <= 0 || tr.DialContext == nil {
		t.Fatalf("transport timeouts not set: tls=%s header=%s", tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout)
	}
	if tr.Proxy == nil {
		t.Fatal("transport ignores HTTP(S)_PROXY")
	}
}

func TestClientSlowButSteadyDownloadSucceeds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Trickle the body out over several idle-timeout periods.
		for _, chunk := range strings.SplitAfter(testIndexJSON, ",") {
			w.Write([]byte(chunk)) //nolint:errcheck
			w.(http.Flusher).Flush()
			time.Sleep(60 * time.Millisecond)
		}
	}))
	defer srv.Close()
	c := clientFor(srv)
	c.IdleTimeout = 250 * time.Millisecond

	ix, err := c.FetchIndex(context.Background(), mustRef(t, "reg.example/team/api"))
	if err != nil || ix.Name != "team/api" {
		t.Fatalf("FetchIndex = %+v, %v", ix, err)
	}
}

func TestClientAbortsStalledDownload(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"schema_version":1,`)) //nolint:errcheck
		w.(http.Flusher).Flush()
		select { // then never send another byte
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)
	c := clientFor(srv)
	c.IdleTimeout = 100 * time.Millisecond

	start := time.Now()
	_, err := c.FetchIndex(context.Background(), mustRef(t, "reg.example/team/api"))
	if err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("err = %v, want a stalled-transfer error", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %s to give up on a stalled download", took)
	}
}

// TestClientDropsTokenOnCrossOriginRedirect is the regression test for the
// bearer token following a redirect to a different port on the same host
// (net/http only strips it when the hostname changes to an unrelated domain).
func TestClientDropsTokenOnCrossOriginRedirect(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]string{} // server -> Authorization it received
	record := func(name string, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seen[name] = r.Header.Get("Authorization")
	}

	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record("other", r)
		w.Write([]byte(testIndexJSON)) //nolint:errcheck
	}))
	defer other.Close()
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/moved/index.json") {
			record("registry, after same-origin redirect", r)
			w.Write([]byte(testIndexJSON)) //nolint:errcheck
			return
		}
		record("registry", r)
		if strings.Contains(r.URL.Path, "/same/") {
			http.Redirect(w, r, "/v1/packs/team/moved/index.json", http.StatusFound)
			return
		}
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound) // same host, different port
	}))
	defer registry.Close()
	c := clientFor(registry)

	if _, err := c.FetchIndex(context.Background(), mustRef(t, "reg.example/team/api")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.FetchIndex(context.Background(), mustRef(t, "reg.example/same/api")); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if seen["registry"] != "Bearer s3cret" {
		t.Errorf("registry got Authorization %q, want the token", seen["registry"])
	}
	if seen["other"] != "" {
		t.Errorf("token leaked across a redirect to another origin: %q", seen["other"])
	}
	if seen["registry, after same-origin redirect"] != "Bearer s3cret" {
		t.Errorf("same-origin redirect lost the token: %q", seen["registry, after same-origin redirect"])
	}
}

// roundTripFunc is a transport that fails every request after calling fn.
type roundTripFunc func()

func (f roundTripFunc) RoundTrip(*http.Request) (*http.Response, error) {
	f()
	return nil, errors.New("no network in this test")
}

// TestClientResolvesTheTokenOncePerHost is the regression test for the
// credential helper (and sessions.json) being re-evaluated on every request.
func TestClientResolvesTheTokenOncePerHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(testIndexJSON)) //nolint:errcheck
	}))
	defer srv.Close()
	c := clientFor(srv)
	var calls atomic.Int32
	c.Token = func(_ context.Context, host string) (string, error) {
		calls.Add(1)
		return "tok-" + host, nil
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.FetchIndex(context.Background(), mustRef(t, "reg.example/team/api")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if _, err := c.FetchIndex(context.Background(), mustRef(t, "other.example/team/api")); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("Token was called %d times for 2 hosts, want 2", got)
	}
}

// TestClientReResolvesTheTokenOnceAfterA401 covers a remembered token going
// stale mid-run (a short-lived helper token): one refresh, then failure.
func TestClientReResolvesTheTokenOnceAfterA401(t *testing.T) {
	var valid atomic.Value
	valid.Store("tok-1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+valid.Load().(string) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(testIndexJSON)) //nolint:errcheck
	}))
	defer srv.Close()
	c := clientFor(srv)
	var calls atomic.Int32
	c.Token = func(context.Context, string) (string, error) {
		calls.Add(1)
		return valid.Load().(string), nil
	}
	ref := mustRef(t, "reg.example/team/api")
	if _, err := c.FetchIndex(context.Background(), ref); err != nil {
		t.Fatal(err)
	}

	valid.Store("tok-2") // the remembered token expires
	if _, err := c.FetchIndex(context.Background(), ref); err != nil {
		t.Fatalf("after the token rotated: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("Token calls = %d, want 2 (initial + one refresh)", got)
	}

	valid.Store("tok-3") // and again: the one refresh is spent
	_, err := c.FetchIndex(context.Background(), ref)
	var se *pack.StatusError
	if !errors.As(err, &se) || se.Status != http.StatusUnauthorized {
		t.Fatalf("second rotation: err = %v, want a 401", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("Token calls = %d after the refresh was spent, want 2", got)
	}
}

func TestClientPassesTheRequestContextToToken(t *testing.T) {
	c := pack.NewClient()
	c.BaseURL = func(string) string { return "http://127.0.0.1:1" }
	type key struct{}
	var got any
	c.Token = func(ctx context.Context, _ string) (string, error) {
		got = ctx.Value(key{})
		return "", errors.New("stop here")
	}
	ctx := context.WithValue(context.Background(), key{}, "request-ctx")
	if _, err := c.FetchIndex(ctx, mustRef(t, "reg.example/team/api")); err == nil || !strings.Contains(err.Error(), "stop here") {
		t.Fatalf("err = %v", err)
	}
	if got != "request-ctx" {
		t.Fatalf("Token got context value %v, want the request's", got)
	}
}

// stallingListener accepts connections and reads only the request headers
// plus a little of the body, then stops reading, so an upload backs up.
func stalledUploadServer(t *testing.T) (baseURL string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); ln.Close() }) //nolint:errcheck,gosec
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close() //nolint:errcheck
				buf := make([]byte, 4096)
				conn.Read(buf) //nolint:errcheck,gosec // headers and the first bytes, then nothing
				<-done
			}()
		}
	}()
	return "http://" + ln.Addr().String()
}

// TestPublishAbortsAStalledUpload is the regression test for the publish PUT
// having no stall protection once the whole-request timeout was removed.
func TestPublishAbortsAStalledUpload(t *testing.T) {
	base := stalledUploadServer(t)
	c := pack.NewClient()
	c.BaseURL = func(string) string { return base }
	c.Token = nil
	c.IdleTimeout = 200 * time.Millisecond

	// Larger than any socket buffer, so the writes must block.
	p := filepath.Join(t.TempDir(), "big.tar.gz")
	if err := os.WriteFile(p, make([]byte, 32<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, _, err := c.PublishFile(context.Background(), mustRef(t, "reg.example/team/api:1.0.0"), p)
	if err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("err = %v, want a stalled-transfer error", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("took %s to give up on a stalled upload", took)
	}
}

// TestPublishSlowButSteadyUploadSucceeds: an upload far longer than the idle
// timeout is fine as long as it keeps moving.
func TestPublishSlowButSteadyUploadSucceeds(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	tarball := bytes.Repeat([]byte("x"), 4<<20)
	var received atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 256<<10)
		for {
			n, err := r.Body.Read(buf)
			received.Add(int64(n))
			if err != nil {
				break
			}
			time.Sleep(20 * time.Millisecond) // ~16 reads: several idle periods in total
		}
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"schema_version":1,"name":"team/api","tag":"1.0.0"}`)) //nolint:errcheck
	}))
	defer srv.Close()
	c := clientFor(srv)
	c.IdleTimeout = 150 * time.Millisecond

	p := filepath.Join(t.TempDir(), "p.tar.gz")
	if err := os.WriteFile(p, tarball, 0o600); err != nil {
		t.Fatal(err)
	}
	m, created, err := c.PublishFile(context.Background(), ref, p)
	if err != nil || !created || m.Tag != "1.0.0" {
		t.Fatalf("PublishFile = %+v, %v, %v", m, created, err)
	}
	if received.Load() != int64(len(tarball)) {
		t.Fatalf("server received %d bytes, want %d", received.Load(), len(tarball))
	}
}

func TestPublishFileRefusesAnOversizedTarballLocally(t *testing.T) {
	c := pack.NewClient()
	c.HTTP.Transport = roundTripFunc(func() { t.Error("an oversized tarball was uploaded") })
	p := filepath.Join(t.TempDir(), "huge.tar.gz")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(pack.MaxTarballBytes + 1); err != nil { // sparse
		t.Fatal(err)
	}
	f.Close() //nolint:errcheck,gosec
	if _, _, err := c.PublishFile(context.Background(), mustRef(t, "reg.example/team/api:1.0.0"), p); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("err = %v, want a size-limit error", err)
	}
}

func TestDownloadTarballStreamsAndHashes(t *testing.T) {
	payload := bytes.Repeat([]byte("pack"), 1<<16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/missing/"):
			http.NotFound(w, r)
		case strings.Contains(r.URL.Path, "/huge/"):
			io.CopyN(w, zeroReader{}, pack.MaxTarballBytes+1) //nolint:errcheck
		default:
			w.Write(payload) //nolint:errcheck
		}
	}))
	defer srv.Close()
	c := clientFor(srv)

	var buf bytes.Buffer
	digest, size, err := c.DownloadTarball(context.Background(), mustRef(t, "reg.example/team/api"), "1.0.0", &buf)
	want := sha256.Sum256(payload)
	if err != nil || size != int64(len(payload)) || digest != hex.EncodeToString(want[:]) || !bytes.Equal(buf.Bytes(), payload) {
		t.Fatalf("DownloadTarball = %s, %d, %v", digest, size, err)
	}
	if _, _, err := c.DownloadTarball(context.Background(), mustRef(t, "reg.example/missing/api"), "1.0.0", io.Discard); !errors.Is(err, pack.ErrNotFound) {
		t.Fatalf("missing: err = %v, want ErrNotFound", err)
	}
	if _, _, err := c.DownloadTarball(context.Background(), mustRef(t, "reg.example/huge/api"), "1.0.0", io.Discard); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversized: err = %v, want a size-limit error", err)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// TestPublishIsRefusedBeforeTheBodyIsSent: the upload asks the registry
// first (Expect: 100-continue), so a refusal is reported as what it is
// instead of racing a multi-megabyte body against a closed connection.
func TestPublishIsRefusedBeforeTheBodyIsSent(t *testing.T) {
	var expect atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expect.Store(r.Header.Get("Expect"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)                                               // without reading the body
		w.Write([]byte(`{"error":"token \"ci\" may not publish to namespace \"team\""}`)) //nolint:errcheck
	}))
	defer srv.Close()
	c := clientFor(srv)

	p := filepath.Join(t.TempDir(), "big.tar.gz")
	if err := os.WriteFile(p, make([]byte, 16<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		_, _, err := c.PublishFile(context.Background(), mustRef(t, "reg.example/team/api:1.0.0"), p)
		var se *pack.StatusError
		if !errors.As(err, &se) || se.Status != http.StatusForbidden || !strings.Contains(se.Detail, "may not publish") {
			t.Fatalf("err = %v, want the registry's 403 and its message", err)
		}
	}
	if got, _ := expect.Load().(string); got != "100-continue" {
		t.Fatalf("Expect header = %q, want 100-continue", got)
	}
}
