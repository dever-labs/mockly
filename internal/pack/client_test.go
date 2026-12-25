package pack_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// TestClientSlowButSteadyDownloadSucceeds: the idle timeout is re-armed by
// every chunk, so a body that takes many times the idle timeout in total —
// but never pauses for that long — gets through.
func TestClientSlowButSteadyDownloadSucceeds(t *testing.T) {
	const idle = 400 * time.Millisecond
	var took time.Duration
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		start := time.Now()
		for i := 0; i < len(testIndexJSON); i++ {
			w.Write([]byte(testIndexJSON[i : i+1])) //nolint:errcheck
			w.(http.Flusher).Flush()
			time.Sleep(idle / 12)
		}
		took = time.Since(start)
	}))
	defer srv.Close()
	c := clientFor(srv)
	c.IdleTimeout = idle
	c.MinRate = -1 // this test is about the idle timer alone

	ix, err := c.FetchIndex(context.Background(), mustRef(t, "reg.example/team/api"))
	if err != nil || ix.Name != "team/api" {
		t.Fatalf("FetchIndex = %+v, %v", ix, err)
	}
	srv.Close() // waits for the handler, so took is set
	if took < 3*idle {
		t.Fatalf("the body only took %s, not several times the %s idle timeout; the test proves nothing", took, idle)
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

// noNetwork is a transport that fails every request after calling fn.
type noNetwork func()

func (f noNetwork) RoundTrip(*http.Request) (*http.Response, error) {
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
	c.HTTP.Transport = noNetwork(func() { t.Error("an oversized tarball was uploaded") })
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

// dripServer sends total bytes of body, one every interval, and reports how
// many it managed to write before the client went away.
func dripServer(t *testing.T, total int, interval time.Duration) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var sent atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(total))
		for i := 0; i < total; i++ {
			if _, err := w.Write([]byte{' '}); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			sent.Add(1)
			select {
			case <-r.Context().Done():
				return
			case <-time.After(interval):
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &sent
}

// TestClientAbortsDripFedDownload is the regression test for a download with
// no total bound: a server sending one byte just inside the idle timeout
// held FetchTarball for as long as it liked (64 MiB at a byte a minute).
func TestClientAbortsDripFedDownload(t *testing.T) {
	const idle = 300 * time.Millisecond
	srv, sent := dripServer(t, 1<<20, idle/10) // never idle; ~33 B/s; would take hours
	c := clientFor(srv)
	c.IdleTimeout = idle
	c.MinRate = 1000 // bytes per second
	c.RateWindow = 250 * time.Millisecond

	// Only so that a client without the rule fails this test instead of
	// hanging it; the rule itself must give up long before.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for name, fetch := range map[string]func() error{
		"tarball": func() error {
			_, _, err := c.DownloadTarball(ctx, mustRef(t, "reg.example/team/api"), "1.0.0", io.Discard)
			return err
		},
		"index": func() error {
			_, err := c.FetchIndex(ctx, mustRef(t, "reg.example/team/api"))
			return err
		},
	} {
		start := time.Now()
		err := fetch()
		took := time.Since(start)
		if !errors.Is(err, pack.ErrTooSlow) {
			t.Fatalf("%s: err = %v after %s, want ErrTooSlow", name, err, took)
		}
		for _, want := range []string{"transfer too slow", "below the minimum of 1000 B/s", "MOCKLY_REGISTRY_MIN_RATE", srv.URL} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error does not mention %q: %v", name, want, err)
			}
		}
		if strings.Contains(err.Error(), "stalled") {
			t.Errorf("%s: reported as stalled, but bytes kept arriving: %v", name, err)
		}
		// Given up on within a couple of windows — not after the megabyte.
		if took > 5*time.Second {
			t.Fatalf("%s: took %s to give up on a drip-fed download", name, took)
		}
	}
	if n := sent.Load(); n > 1000 {
		t.Fatalf("server got %d bytes out before the client gave up", n)
	}
}

// TestClientMinRateLeavesHonestTransfersAlone: a transfer that is slow in
// absolute terms but above the minimum, one that finishes inside the first
// window, and any transfer with the rule disabled, all complete.
func TestClientMinRateLeavesHonestTransfersAlone(t *testing.T) {
	ref := mustRef(t, "reg.example/team/api")
	t.Run("above the minimum over many windows", func(t *testing.T) {
		srv, _ := dripServer(t, 60, 10*time.Millisecond) // ~100 B/s for ~0.6s
		c := clientFor(srv)
		c.MinRate, c.RateWindow = 2, 100*time.Millisecond
		if _, n, err := c.DownloadTarball(context.Background(), ref, "1.0.0", io.Discard); err != nil || n != 60 {
			t.Fatalf("DownloadTarball = %d, %v", n, err)
		}
	})
	t.Run("short transfer below the rate, inside the grace window", func(t *testing.T) {
		srv, _ := dripServer(t, 5, 10*time.Millisecond)
		c := clientFor(srv)
		c.MinRate, c.RateWindow = 1<<20, 5*time.Second
		if _, n, err := c.DownloadTarball(context.Background(), ref, "1.0.0", io.Discard); err != nil || n != 5 {
			t.Fatalf("DownloadTarball = %d, %v", n, err)
		}
	})
	t.Run("rule disabled", func(t *testing.T) {
		srv, _ := dripServer(t, 30, 10*time.Millisecond)
		c := clientFor(srv)
		c.MinRate, c.RateWindow = -1, 50*time.Millisecond
		if _, n, err := c.DownloadTarball(context.Background(), ref, "1.0.0", io.Discard); err != nil || n != 30 {
			t.Fatalf("DownloadTarball = %d, %v", n, err)
		}
	})
}

func TestMinRateFromEnv(t *testing.T) {
	var warnings []string
	prev := pack.Warning
	pack.Warning = func(msg string) { warnings = append(warnings, msg) }
	defer func() { pack.Warning = prev }()
	for value, want := range map[string]int64{"": 0, "4096": 4096, " 100 ": 100, "0": -1, "-5": 0, "fast": 0, "1.5": 0} {
		t.Setenv("MOCKLY_REGISTRY_MIN_RATE", value)
		warnings = nil
		if got := pack.MinRateFromEnv(); got != want {
			t.Errorf("MOCKLY_REGISTRY_MIN_RATE=%q: %d, want %d", value, got, want)
		}
		if bad := value == "-5" || value == "fast" || value == "1.5"; bad != (len(warnings) == 1) {
			t.Errorf("MOCKLY_REGISTRY_MIN_RATE=%q: warnings = %q", value, warnings)
		}
		if got := pack.NewClient().MinRate; got != want {
			t.Errorf("NewClient with MOCKLY_REGISTRY_MIN_RATE=%q: MinRate = %d, want %d", value, got, want)
		}
	}
}

// slowBody yields one byte per read, sleeping first.
type slowBody struct {
	left   int
	delay  time.Duration
	closed bool
}

func (s *slowBody) Read(p []byte) (int, error) {
	if s.left == 0 {
		return 0, io.EOF
	}
	time.Sleep(s.delay)
	s.left--
	p[0] = 'x'
	return 1, nil
}

func (s *slowBody) Close() error { s.closed = true; return nil }

// TestUploadGuardEnforcesMinRate: the same rule on a request body, which is
// what a publish streams. (The transport reads the next chunk once the
// connection took the previous one, so reads measure progress.)
func TestUploadGuardEnforcesMinRate(t *testing.T) {
	c := pack.NewClient()
	c.IdleTimeout = time.Second
	c.MinRate, c.RateWindow = 1000, 100*time.Millisecond

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	src := &slowBody{left: 1000, delay: 10 * time.Millisecond}
	body := pack.GuardedUpload(c, cancel, src)
	start := time.Now()
	_, err := io.Copy(io.Discard, body)
	if !errors.Is(err, pack.ErrTooSlow) {
		t.Fatalf("err = %v, want ErrTooSlow", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("took %s", took)
	}
	// The request itself is cancelled, with the reason as its cause.
	select {
	case <-ctx.Done():
	default:
		t.Fatal("the request context was not cancelled")
	}
	if !errors.Is(context.Cause(ctx), pack.ErrTooSlow) {
		t.Fatalf("cause = %v", context.Cause(ctx))
	}
	if err := body.Close(); err != nil || !src.closed {
		t.Fatalf("Close = %v, underlying closed = %v", err, src.closed)
	}

	// A body that keeps up is passed through untouched, to its EOF.
	ctx2, cancel2 := context.WithCancelCause(context.Background())
	defer cancel2(nil)
	fast := pack.GuardedUpload(c, cancel2, io.NopCloser(strings.NewReader(strings.Repeat("x", 1<<20))))
	if n, err := io.Copy(io.Discard, fast); err != nil || n != 1<<20 || ctx2.Err() != nil {
		t.Fatalf("fast upload: n = %d, err = %v, ctx = %v", n, err, ctx2.Err())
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

func TestDownloadTarballStreamsToTheWriter(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 1<<16) // 1 MiB
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v1/packs/team/api/1.0.0/pack.tar.gz") {
			http.NotFound(w, r)
			return
		}
		w.Write(payload) //nolint:errcheck
	}))
	defer srv.Close()
	c := clientFor(srv)
	var got bytes.Buffer
	sum, n, err := c.DownloadTarball(context.Background(), mustRef(t, "reg.example/team/api"), "1.0.0", &got)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(payload)) || !bytes.Equal(got.Bytes(), payload) || "sha256-"+sum != pack.DigestBytes(payload) {
		t.Fatalf("n = %d, digest = %s", n, sum)
	}
	if _, _, err := c.DownloadTarball(context.Background(), mustRef(t, "reg.example/team/api"), "9.9.9", io.Discard); !errors.Is(err, pack.ErrNotFound) {
		t.Fatalf("missing version: err = %v", err)
	}
}

// TestClientResponseSizeLimits: each kind of document has its cap, and a
// response over it is an error rather than something read to the end.
func TestClientResponseSizeLimits(t *testing.T) {
	var size atomic.Int64
	var sent atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chunk := bytes.Repeat([]byte(" "), 64<<10)
		for left := size.Load(); left > 0; left -= int64(len(chunk)) {
			n, err := w.Write(chunk[:min(int64(len(chunk)), left)])
			sent.Add(int64(n))
			if err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	c := clientFor(srv)
	ref := mustRef(t, "reg.example/team/api")
	ctx := context.Background()

	for name, tc := range map[string]struct {
		limit int64
		fetch func() error
	}{
		"index.json":    {4 << 20, func() error { _, err := c.FetchIndex(ctx, ref); return err }},
		"manifest.json": {256 << 10, func() error { _, _, err := c.FetchManifest(ctx, ref, "1.0.0"); return err }},
		"pack.tar.gz": {pack.MaxTarballBytes, func() error {
			_, _, err := c.DownloadTarball(ctx, ref, "1.0.0", io.Discard)
			return err
		}},
	} {
		// One byte over the cap is refused, as such...
		size.Store(tc.limit + 1)
		err := tc.fetch()
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("larger than the %d-byte limit", tc.limit)) {
			t.Errorf("%s over its limit: err = %v", name, err)
		}
		// ...and exactly the cap is not a size error (the JSON documents
		// then fail to parse, being all spaces).
		size.Store(tc.limit)
		if err := tc.fetch(); err != nil && strings.Contains(err.Error(), "larger than") {
			t.Errorf("%s at its limit: err = %v", name, err)
		}
	}

	// Far over the cap: the client stops reading instead of taking it all.
	size.Store(64 << 20)
	sent.Store(0)
	if _, _, err := c.FetchManifest(ctx, ref, "1.0.0"); err == nil {
		t.Fatal("a 64 MiB manifest.json was accepted")
	}
	c.HTTP.CloseIdleConnections()
	if n := sent.Load(); n > 32<<20 {
		t.Errorf("the client let the server send %d bytes of a manifest capped at 256 KiB", n)
	}
}

// TestClientRefusesHTTPSDowngradeRedirect: a registry reached over https
// can't send the client on to plain http.
func TestClientRefusesHTTPSDowngradeRedirect(t *testing.T) {
	var plainHits atomic.Int64
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		plainHits.Add(1)
		w.Write([]byte(testIndexJSON)) //nolint:errcheck
	}))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/stay/") {
			w.Write([]byte(testIndexJSON)) //nolint:errcheck
			return
		}
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusFound)
	}))
	defer secure.Close()

	c := clientFor(secure)
	c.HTTP.Transport = secure.Client().Transport // trusts the test certificate; the redirect policy is the client's own

	if _, err := c.FetchIndex(context.Background(), mustRef(t, "reg.example/stay/api")); err != nil {
		t.Fatalf("https without a redirect: %v", err)
	}
	_, err := c.FetchIndex(context.Background(), mustRef(t, "reg.example/team/api"))
	if err == nil || !strings.Contains(err.Error(), "refusing redirect from https to http") {
		t.Fatalf("err = %v, want the downgrade refused", err)
	}
	if n := plainHits.Load(); n != 0 {
		t.Fatalf("the plain-http server was contacted %d time(s)", n)
	}
}

// TestClientCapsRedirects: ten hops are followed, an eleventh is not.
func TestClientCapsRedirects(t *testing.T) {
	var hops atomic.Int64
	var allowed atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n := hops.Add(1); n > allowed.Load() {
			w.Write([]byte(testIndexJSON)) //nolint:errcheck
			return
		}
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	}))
	defer srv.Close()
	c := clientFor(srv)
	ref := mustRef(t, "reg.example/team/api")

	allowed.Store(9) // 9 redirects, then the answer: 10 requests
	if _, err := c.FetchIndex(context.Background(), ref); err != nil {
		t.Fatalf("9 redirects: %v", err)
	}
	hops.Store(0)
	allowed.Store(1000)
	_, err := c.FetchIndex(context.Background(), ref)
	if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatalf("endless redirects: err = %v", err)
	}
	if n := hops.Load(); n != 10 {
		t.Fatalf("made %d requests before giving up, want 10", n)
	}
}

// roundTripFunc lets a test stand in for the network.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestClientDropsTokenWhenOnlyTheSchemeChanges covers the scheme half of the
// same-origin rule: same host, same explicit port, http instead of https (or
// the reverse) is another origin, and does not get the token.
func TestClientDropsTokenWhenOnlyTheSchemeChanges(t *testing.T) {
	var seen []string
	c := pack.NewClient()
	c.BaseURL = func(host string) string { return "http://" + host }
	c.Token = func(context.Context, string) (string, error) { return "s3cret", nil }
	c.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.Scheme+" "+r.Header.Get("Authorization"))
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(testIndexJSON)), Request: r}
		if r.URL.Scheme == "http" {
			resp.StatusCode = http.StatusFound
			resp.Header.Set("Location", "https://"+r.URL.Host+r.URL.Path) // same host, same port
			resp.Body = http.NoBody
		}
		return resp, nil
	})
	if _, err := c.FetchIndex(context.Background(), mustRef(t, "reg.example:8443/team/api")); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] != "http Bearer s3cret" || seen[1] != "https " {
		t.Fatalf("requests = %q, want the token on the first only", seen)
	}

	u := func(s string) *url.URL {
		parsed, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"https://reg.example/x", "https://reg.example/y", true},
		{"https://reg.example/x", "https://REG.example:443/y", true},
		{"http://reg.example/x", "http://reg.example:80/y", true},
		{"http://reg.example:8443/x", "https://reg.example:8443/x", false}, // scheme only
		{"https://reg.example/x", "https://reg.example:8443/x", false},     // port only
		{"https://reg.example/x", "https://sub.reg.example/x", false},      // host only
		{"http://reg.example/x", "https://reg.example/x", false},
	} {
		if got := pack.SameOrigin(u(tc.a), u(tc.b)); got != tc.same {
			t.Errorf("SameOrigin(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.same)
		}
	}
}
