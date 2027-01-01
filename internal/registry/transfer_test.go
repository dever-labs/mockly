package registry_test

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	mrand "math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

// ── helpers ─────────────────────────────────────────────────────────────

// gatherMetrics renders the server's metrics without going through a
// listener (so it works after Serve has returned).
func gatherMetrics(t *testing.T, srv *registry.Server) string {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.MetricsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

// rawPut opens a connection and sends the head of a publish request — the
// body is the caller's to write (or not). size < 0 announces a chunked body.
func rawPut(t *testing.T, addr, path, token string, size int64, expectContinue bool) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() }) //nolint:errcheck,gosec
	var head strings.Builder
	fmt.Fprintf(&head, "PUT %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/gzip\r\n", path, addr)
	if token != "" {
		fmt.Fprintf(&head, "Authorization: Bearer %s\r\n", token)
	}
	if size < 0 {
		head.WriteString("Transfer-Encoding: chunked\r\n")
	} else {
		fmt.Fprintf(&head, "Content-Length: %d\r\n", size)
	}
	if expectContinue {
		head.WriteString("Expect: 100-continue\r\n")
	}
	head.WriteString("\r\n")
	if _, err := io.WriteString(conn, head.String()); err != nil {
		t.Fatal(err)
	}
	return conn, bufio.NewReader(conn)
}

// readResponse reads one response (skipping a 100 Continue) within timeout;
// its body is read in full and can be read again from resp.Body.
func readResponse(t *testing.T, conn net.Conn, br *bufio.Reader, timeout time.Duration) *http.Response {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(timeout)) //nolint:errcheck,gosec
	defer conn.SetReadDeadline(time.Time{})       //nolint:errcheck
	for {
		resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodPut})
		if err != nil {
			t.Fatalf("no response within %s: %v", timeout, err)
		}
		if resp.StatusCode == http.StatusContinue {
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return resp
	}
}

// bodyOf returns the (already buffered) body of a readResponse response.
func bodyOf(resp *http.Response) string {
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// bigVersion puts a version with a tarball of the given size straight into
// the storage directory, for tests that only download it. The tarball is
// random bytes, not a pack.
func bigVersion(t *testing.T, storage, name, tag string, size int64) {
	t.Helper()
	dir := filepath.Join(storage, "v1", "packs", filepath.FromSlash(name), tag)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "manifest.json"), "{}")
	write(t, filepath.Join(dir, "info.json"), "{}")
	f, err := os.Create(filepath.Join(dir, "pack.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()                                                             //nolint:errcheck
	if _, err := io.CopyN(f, mrand.New(mrand.NewSource(1)), size); err != nil { //nolint:gosec // test data
		t.Fatal(err)
	}
}

// putFile publishes the file at path as refPath with token, streaming it.
func putFile(addr, refPath, token, path string) (int, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close() //nolint:errcheck
	fi, err := f.Stat()
	if err != nil {
		return 0, "", err
	}
	req, err := http.NewRequest(http.MethodPut, "http://"+addr+"/v1/packs/"+refPath, f)
	if err != nil {
		return 0, "", err
	}
	req.ContentLength = fi.Size()
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(body), nil
}

// ── P1: memory ──────────────────────────────────────────────────────────

// serverMemoryBudget is the most the heap may grow, and the most that may be
// allocated in total, while the server handles eight uploads at once,
// whatever they contain. Each of the uploads below is larger than this —
// the honest pack in its compressed form, both in their unpacked form — so
// holding any one of them in memory, even once, even briefly, blows the
// budget. (The server stays around 3 MiB.)
const serverMemoryBudget = 32 << 20

// measureHeap runs fn and fails the test if the heap grew by more than
// serverMemoryBudget at any sampled moment, or if more than that was
// allocated in total (which is exact, not sampled, and doesn't depend on
// when the collector runs).
func measureHeap(t *testing.T, what string, fn func()) {
	t.Helper()
	runtime.GC()
	var before, after, sample runtime.MemStats
	runtime.ReadMemStats(&before)
	var peak atomic.Uint64
	peak.Store(before.HeapAlloc)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				runtime.ReadMemStats(&sample)
				if sample.HeapAlloc > peak.Load() {
					peak.Store(sample.HeapAlloc)
				}
			}
		}
	}()
	start := time.Now()
	fn()
	took := time.Since(start)
	close(stop)
	<-stopped
	runtime.ReadMemStats(&after)
	total, growth := after.TotalAlloc-before.TotalAlloc, peak.Load()-before.HeapAlloc
	t.Logf("%-34s allocated %7.2f MiB in total, peak heap growth %6.2f MiB, in %s",
		what+":", float64(total)/(1<<20), float64(growth)/(1<<20), took.Round(time.Millisecond))
	if growth > serverMemoryBudget {
		t.Errorf("%s grew the heap by %d bytes at its peak, over the %d-byte budget: something is holding pack content in memory", what, growth, serverMemoryBudget)
	}
	if total > serverMemoryBudget {
		t.Errorf("%s allocated %d bytes in total, over the %d-byte budget: something is holding pack content in memory", what, total, serverMemoryBudget)
	}
}

// writeBomb writes a gzipped tar whose single entry is size zero bytes: a
// megabyte or less on the wire, size bytes for anything that unpacks it
// into memory.
func writeBomb(t *testing.T, size int64) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "bomb.tar.gz")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "mockly.yaml", Mode: 0o644, Size: size, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(tw, zeros{}, size); err != nil {
		t.Fatal(err)
	}
	for _, c := range []io.Closer{tw, gz, f} {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// buildLargePack builds a real pack with zeroBytes of zeros (so it unpacks
// large) and randomBytes of incompressible data (so its tarball is large),
// and returns the tarball's path.
func buildLargePack(t *testing.T, ref pack.Reference, zeroBytes, randomBytes int64) string {
	t.Helper()
	src := t.TempDir()
	write(t, filepath.Join(src, "pack.yaml"), "description: as large as a pack gets\ninclude: [fixtures/zeros.bin, fixtures/random.bin]\n")
	write(t, filepath.Join(src, "mockly.yaml"), "protocols:\n  http:\n    enabled: true\n    port: 8080\n")
	if err := os.MkdirAll(filepath.Join(src, "fixtures"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(src, "fixtures", "zeros.bin"), "")
	if err := os.Truncate(filepath.Join(src, "fixtures", "zeros.bin"), zeroBytes); err != nil {
		t.Fatal(err)
	}
	rf, err := os.Create(filepath.Join(src, "fixtures", "random.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(rf, mrand.New(mrand.NewSource(1)), randomBytes); err != nil { //nolint:gosec // test data
		t.Fatal(err)
	}
	if err := rf.Close(); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "large.tar.gz")
	if _, err := pack.Build(src, ref, pack.BuildOptions{OutputPath: out}); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestUploadsUseBoundedMemory is the server-level regression test for the
// registry being OOM-killed by uploads: a 1 MB tarball with one 255 MiB
// entry took a 512Mi pod from 42 MB to 618 MB and killed it, and so did an
// honest pack of maximal size. It runs a real server on a real listener and
// sends it eight of each at once.
func TestUploadsUseBoundedMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("uploads several hundred MiB")
	}
	const uploads = 8
	s := serve(t, func(c *registry.Config) {
		c.MaxConcurrentUploads, c.MaxConcurrentUploadsPerToken = uploads, uploads
		c.MinFreeBytes = -1
	})
	unpacked, zeroBytes, randomBytes := int64(255<<20), int64(200<<20), int64(48<<20)
	if raceEnabled { // the race detector makes inflating and hashing several times slower
		unpacked, zeroBytes, randomBytes = 96<<20, 72<<20, 24<<20
	}
	bomb := writeBomb(t, unpacked)
	if fi, _ := os.Stat(bomb); fi.Size() > 2<<20 {
		t.Fatalf("the bomb is %d bytes on the wire; it should be tiny", fi.Size())
	}
	ref := s.ref("team/large:1.0.0")
	large := buildLargePack(t, ref, zeroBytes, randomBytes)
	fi, err := os.Stat(large)
	if err != nil {
		t.Fatal(err)
	}
	if !raceEnabled && fi.Size() <= serverMemoryBudget {
		t.Fatalf("the honest pack (%d bytes) is too small to prove anything against a %d-byte budget", fi.Size(), serverMemoryBudget)
	}
	t.Logf("bomb: %d bytes unpacking to %d MiB; honest pack: %.1f MiB tarball unpacking to %d MiB",
		func() int64 { fi, _ := os.Stat(bomb); return fi.Size() }(), unpacked>>20, float64(fi.Size())/(1<<20), (zeroBytes+randomBytes)>>20)

	all := func(path string, check func(status int, body string)) {
		var wg sync.WaitGroup
		for range uploads {
			wg.Add(1)
			go func() {
				defer wg.Done()
				status, body, err := putFile(s.addr, "team/large/1.0.0", adminToken, path)
				if err != nil {
					t.Errorf("upload: %v", err)
					return
				}
				check(status, body)
			}()
		}
		wg.Wait()
	}

	measureHeap(t, "8 concurrent decompression bombs", func() {
		all(bomb, func(status int, body string) {
			if status != http.StatusBadRequest {
				t.Errorf("bomb: status %d (%s), want 400", status, body)
			}
		})
	})
	if _, err := os.Stat(filepath.Join(s.storage, "v1")); !os.IsNotExist(err) {
		t.Fatalf("a bomb was published: %v", err)
	}

	var created, unchanged atomic.Int32
	measureHeap(t, "8 concurrent maximal packs", func() {
		all(large, func(status int, body string) {
			switch status {
			case http.StatusCreated:
				created.Add(1)
			case http.StatusOK:
				unchanged.Add(1)
			default:
				t.Errorf("honest pack: status %d (%s)", status, body)
			}
		})
	})
	if created.Load() != 1 || unchanged.Load() != uploads-1 {
		t.Fatalf("%d uploads of one version: %d created, %d unchanged; want 1 and %d", uploads, created.Load(), unchanged.Load(), uploads-1)
	}

	// And it comes back out the same way.
	measureHeap(t, "8 concurrent downloads of it", func() {
		var wg sync.WaitGroup
		for range uploads {
			wg.Add(1)
			go func() {
				defer wg.Done()
				resp, err := http.Get(s.url() + "/v1/packs/team/large/1.0.0/pack.tar.gz")
				if err != nil {
					t.Errorf("download: %v", err)
					return
				}
				defer resp.Body.Close() //nolint:errcheck
				if n, err := io.Copy(io.Discard, resp.Body); err != nil || n != fi.Size() {
					t.Errorf("download: %d bytes, %v; want %d", n, err, fi.Size())
				}
			}()
		}
		wg.Wait()
	})
	if entries, _ := os.ReadDir(filepath.Join(s.storage, "_staging")); len(entries) != 0 {
		t.Errorf("uploads left in staging: %v", entries)
	}
}

// ── P2: downloads and connections ───────────────────────────────────────

// stalledDownload asks for path and never reads the response. It returns
// the connection and when the server gave up on it (the channel is closed
// when the connection is, as observed from this side on a later read).
func stalledDownload(t *testing.T, addr, path string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() }) //nolint:errcheck,gosec
	// A small receive buffer, so the server's writes back up quickly.
	if tc, ok := conn.(*net.TCPConn); ok {
		tc.SetReadBuffer(4 << 10) //nolint:errcheck,gosec
	}
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", path, addr); err != nil {
		t.Fatal(err)
	}
	return conn
}

// TestStalledDownloadIsCutOff is the regression test for a client that asks
// for a tarball and then stops reading: it held the response, its buffers
// and two file descriptors for the server's whole 30-minute write timeout,
// and a thousand of them at once cost nothing to send. Now every write has
// its own deadline, so the connection is dropped once the client has taken
// nothing for the idle timeout.
func TestStalledDownloadIsCutOff(t *testing.T) {
	// What a client may still read after the reset: what had already reached
	// its own receive buffer. macOS hands that over before reporting the
	// reset, and its loopback buffers are larger (CI: 311-524 KiB).
	stalledLeftover := int64(256 << 10)
	if runtime.GOOS == "darwin" {
		stalledLeftover = 1 << 20
	}
	s := serveWith(t, nil, func(srv *registry.Server) {
		srv.SetTransferRules(300*time.Millisecond, time.Hour, 0, 0)
	})
	bigVersion(t, s.storage, "team/big", "1.0.0", 48<<20)
	const clients = 20
	var stalled []net.Conn
	for range clients {
		stalled = append(stalled, stalledDownload(t, s.addr, "/v1/packs/team/big/1.0.0/pack.tar.gz"))
	}
	waitFor(t, "the downloads to be in progress", func() bool { return s.srv.OpenConnections() >= clients })
	start := time.Now()
	waitFor(t, "the server to drop the stalled downloads", func() bool {
		return metricValue(gatherMetrics(t, s.srv), `mockly_registry_transfers_aborted_total{direction="download",reason="idle"}`) == clients
	})
	waitFor(t, "their connections to be closed", func() bool { return s.srv.OpenConnections() == 0 })
	t.Logf("%d stalled downloads were dropped %s after they stalled (idle timeout 300ms)", clients, time.Since(start).Round(10*time.Millisecond))
	// Dropped means reset: what was queued for the client is thrown away,
	// not left in the kernel for as long as the client stays away. A client
	// that comes back finds a dead connection, not megabytes still waiting.
	for i, conn := range stalled {
		conn.SetReadDeadline(time.Now().Add(5 * time.Second)) //nolint:errcheck,gosec
		n, err := io.Copy(io.Discard, conn)
		if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("stalled download %d: after the server dropped it the client read %d more bytes to a clean end (err %v); the connection was closed gracefully, leaving its send buffer in the kernel — want a reset", i, n, err)
		}
		if n > stalledLeftover {
			t.Fatalf("stalled download %d: the client could still read %d bytes after the server dropped it", i, n)
		}
	}
	if !strings.Contains(s.logs.String(), `"aborted":"idle"`) {
		t.Errorf("the access log doesn't say the responses were cut off:\n%s", s.logs.String())
	}
	// A client that does read is not affected, however long it takes in total.
	resp, err := http.Get(s.url() + "/v1/packs/team/big/1.0.0/pack.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	var n int64
	buf := make([]byte, 1<<20)
	for {
		m, err := resp.Body.Read(buf)
		n += int64(m)
		if err != nil {
			break
		}
		if n%(8<<20) < int64(m) {
			time.Sleep(100 * time.Millisecond) // slower than the idle timeout in total, never idle for it
		}
	}
	if n != 48<<20 {
		t.Fatalf("a reading client got %d bytes of %d", n, 48<<20)
	}
}

// TestTrickledDownloadIsCutOff: a client that keeps reading — so the idle
// timeout never fires — but far below the minimum rate is cut off too.
func TestTrickledDownloadIsCutOff(t *testing.T) {
	s := serveWith(t, nil, func(srv *registry.Server) {
		srv.SetTransferRules(10*time.Second, 400*time.Millisecond, 4<<20, 0) // at least 4 MiB/s
	})
	bigVersion(t, s.storage, "team/big", "1.0.0", 48<<20)
	conn := stalledDownload(t, s.addr, "/v1/packs/team/big/1.0.0/pack.tar.gz")
	type end struct {
		n   int64
		err error
	}
	done := make(chan end, 1)
	go func() {
		var n int64
		buf := make([]byte, 2<<10)
		for {
			m, err := conn.Read(buf)
			n += int64(m)
			if err != nil {
				done <- end{n, err}
				return
			}
			time.Sleep(20 * time.Millisecond) // ~100 KiB/s
		}
	}()
	select {
	case e := <-done:
		if e.n >= 48<<20 {
			t.Fatalf("the trickled download completed (%d bytes)", e.n)
		}
		// Cut off means reset: a graceful close would let the client go on
		// draining what was queued for it, at its own pace, to a clean end.
		if errors.Is(e.err, io.EOF) {
			t.Fatalf("the trickled download ended cleanly after %d bytes: the connection was closed gracefully, not reset", e.n)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("a download at ~100 KiB/s against a 4 MiB/s minimum was still running after 8s")
	}
	waitFor(t, "the abort to be counted", func() bool {
		return metricValue(gatherMetrics(t, s.srv), `mockly_registry_transfers_aborted_total{direction="download",reason="slow"}`) == 1
	})
}

// TestConnectionCap: at most max_connections are open on the main listener;
// one more is closed on arrival and counted, and the registry answers again
// as soon as a connection is freed.
func TestConnectionCap(t *testing.T) {
	const limit = 5
	s := serve(t, func(c *registry.Config) { c.MaxConnections = limit })
	var held []net.Conn
	for range limit {
		conn, err := net.Dial("tcp", s.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close() //nolint:errcheck
		held = append(held, conn)
	}
	waitFor(t, "the connections to be accepted", func() bool { return s.srv.OpenConnections() == limit })

	// One over: closed without a byte of response.
	over, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer over.Close()                                               //nolint:errcheck
	io.WriteString(over, "GET /healthz HTTP/1.1\r\nHost: x\r\n\r\n") //nolint:errcheck,gosec
	over.SetReadDeadline(time.Now().Add(5 * time.Second))            //nolint:errcheck,gosec
	if n, err := over.Read(make([]byte, 1)); err == nil || n != 0 || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the connection over the cap was served (read %d bytes, err %v); want it closed", n, err)
	}
	if got := s.srv.OpenConnections(); got != limit {
		t.Fatalf("%d connections open with a cap of %d", got, limit)
	}
	if got := metricValue(gatherMetrics(t, s.srv), "mockly_registry_connections_rejected_total"); got < 1 {
		t.Fatalf("mockly_registry_connections_rejected_total = %v, want at least 1", got)
	}
	if got := metricValue(gatherMetrics(t, s.srv), "mockly_registry_connections_open"); got != limit {
		t.Fatalf("mockly_registry_connections_open = %v, want %d", got, limit)
	}

	// Free one: the next client is served.
	held[0].Close() //nolint:errcheck,gosec
	waitFor(t, "the slot to be freed", func() bool { return s.srv.OpenConnections() == limit-1 })
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	resp, err := client.Get(s.url() + "/healthz")
	if err != nil {
		t.Fatalf("after freeing a connection: %v", err)
	}
	resp.Body.Close() //nolint:errcheck,gosec
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("after freeing a connection: %s", resp.Status)
	}
}

// TestUnreadRequestBodiesAreNotWaitedFor: a request whose body no handler
// reads (a GET with a body; a publish refused before reading it) can't hold
// its connection open by trickling that body — net/http drains what is left
// of a body after the handler, and without a deadline it would wait for as
// long as the client cared to keep going.
func TestUnreadRequestBodiesAreNotWaitedFor(t *testing.T) {
	s := serveWith(t, nil, func(srv *registry.Server) { srv.SetBodyWait(300 * time.Millisecond) })
	for name, head := range map[string]string{
		"a GET with a chunked body":        "GET /v1/search HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n",
		"a publish refused up front":       "PUT /v1/packs/team/api/1.0.0 HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n",
		"a request for an unknown route":   "POST /nope HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\n",
		"a GET with a small declared body": "GET /healthz HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			before := s.srv.OpenConnections()
			conn, err := net.Dial("tcp", s.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close() //nolint:errcheck
			if _, err := io.WriteString(conn, head); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the connection to be accepted", func() bool { return s.srv.OpenConnections() == before+1 })
			// The body never comes. The server must let go of the
			// connection by itself.
			deadline := time.Now().Add(5 * time.Second)
			for s.srv.OpenConnections() > before {
				if time.Now().After(deadline) {
					t.Fatalf("the server still holds the connection %s after the request (body wait 300ms)", 5*time.Second)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}

// ── P3: request limits ──────────────────────────────────────────────────

// TestOversizedRequestsAreRefusedEarly: a megabyte of request line or
// headers is refused by the HTTP server itself (431), and a request target
// over 8 KiB by the API before anything parses it (414).
func TestOversizedRequestsAreRefusedEarly(t *testing.T) {
	s := serve(t, nil)
	send := func(head string) *http.Response {
		t.Helper()
		conn, err := net.Dial("tcp", s.addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()            //nolint:errcheck
		go io.WriteString(conn, head) //nolint:errcheck // the server may stop reading part-way
		return readResponse(t, conn, bufio.NewReader(conn), 10*time.Second)
	}
	// A target over the API's cap but within the header cap.
	resp := send("GET /v1/search?q=" + strings.Repeat("a+", registry.MaxRequestTarget/2) + " HTTP/1.1\r\nHost: x\r\n\r\n")
	if resp.StatusCode != http.StatusRequestURITooLong || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("a %d-byte request target: %s (%s), want 414 as JSON", registry.MaxRequestTarget+20, resp.Status, bodyOf(resp))
	}
	// The megabyte of search terms from the review: refused by the header cap.
	resp = send("GET /v1/search?q=" + strings.Repeat("a+", 500_000) + " HTTP/1.1\r\nHost: x\r\n\r\n")
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("a 1 MB request line: %s, want 431", resp.Status)
	}
	resp = send("GET /healthz HTTP/1.1\r\nHost: x\r\nX-Padding: " + strings.Repeat("a", registry.MaxHeaderBytes+(8<<10)) + "\r\n\r\n")
	if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Fatalf("a header block over %d bytes: %s, want 431", registry.MaxHeaderBytes, resp.Status)
	}
	// A normal request still fits, generously.
	resp = send("GET /healthz HTTP/1.1\r\nHost: x\r\nX-Padding: " + strings.Repeat("a", 16<<10) + "\r\n\r\n")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a request with 16 KiB of headers: %s", resp.Status)
	}
}

// ── P4: uploads ─────────────────────────────────────────────────────────

// TestUploadSlots: the publishes in progress are bounded per token and in
// total, a publish over either limit is answered 429 with Retry-After
// before any of its body is read, and a slot is free again as soon as its
// publish is over.
func TestUploadSlots(t *testing.T) {
	s := serve(t, func(c *registry.Config) {
		c.MaxConcurrentUploads, c.MaxConcurrentUploadsPerToken = 3, 2
	})
	hold := func(token, refPath string) net.Conn {
		t.Helper()
		before := metricValue(gatherMetrics(t, s.srv), "mockly_registry_uploads_in_flight")
		conn, _ := rawPut(t, s.addr, "/v1/packs/"+refPath, token, 1<<20, false)
		if _, err := conn.Write(make([]byte, 1024)); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the upload to take a slot", func() bool {
			return metricValue(gatherMetrics(t, s.srv), "mockly_registry_uploads_in_flight") == before+1
		})
		return conn
	}
	// refused sends a publish that announces its body with Expect:
	// 100-continue and never sends a byte of it.
	refused := func(token, refPath string) *http.Response {
		t.Helper()
		conn, br := rawPut(t, s.addr, "/v1/packs/"+refPath, token, 1<<20, true)
		return readResponse(t, conn, br, 5*time.Second)
	}

	a := hold(teamToken, "team/a/1.0.0")
	hold(teamToken, "team/b/1.0.0")
	resp := refused(teamToken, "team/c/1.0.0")
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" || !strings.Contains(bodyOf(resp), `token \"team\"`) {
		t.Fatalf("a third upload from one token (limit 2): %s, Retry-After %q", resp.Status, resp.Header.Get("Retry-After"))
	}
	// Another token still gets in — until the server-wide limit.
	hold(adminToken, "other/a/1.0.0")
	resp = refused(adminToken, "other/b/1.0.0")
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" || strings.Contains(bodyOf(resp), "for token") {
		t.Fatalf("a fourth upload (server limit 3): %s", resp.Status)
	}
	exposition := gatherMetrics(t, s.srv)
	for series, want := range map[string]float64{
		`mockly_registry_uploads_throttled_total{limit="token"}`:  1,
		`mockly_registry_uploads_throttled_total{limit="server"}`: 1,
		`mockly_registry_publishes_total{result="throttled"}`:     2,
		"mockly_registry_uploads_in_flight":                       3,
	} {
		if got := metricValue(exposition, series); got != want {
			t.Errorf("%s = %v, want %v", series, got, want)
		}
	}
	// Whoever isn't a publisher is unaffected: 401 and 403 come first.
	if resp := refused("", "team/c/1.0.0"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("an anonymous publish while the slots are taken: %s, want 401", resp.Status)
	}
	// Giving up an upload frees its slot.
	a.Close() //nolint:errcheck,gosec
	waitFor(t, "the slot of the abandoned upload to be freed", func() bool {
		return metricValue(gatherMetrics(t, s.srv), "mockly_registry_uploads_in_flight") == 2
	})
	ref := s.ref("team/c:1.0.0")
	c := pack.NewClient()
	c.Token = func(context.Context, string) (string, error) { return teamToken, nil }
	if _, created, err := c.Publish(context.Background(), ref, buildPack(t, ref, "v1", "d")); err != nil || !created {
		t.Fatalf("publish once a slot is free: created=%v err=%v", created, err)
	}
}

// TestOversizedUploads covers both ways an upload can be too large: one that
// says so up front is refused before its body is read, and one that doesn't
// (chunked) is cut off at the cap as it streams in.
func TestOversizedUploads(t *testing.T) {
	if testing.Short() {
		t.Skip("uploads 64 MiB")
	}
	s := serve(t, func(c *registry.Config) { c.MinFreeBytes = -1 })

	conn, br := rawPut(t, s.addr, "/v1/packs/team/api/1.0.0", adminToken, pack.MaxTarballBytes+1, true)
	resp := readResponse(t, conn, br, 5*time.Second)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("a declared size over the limit, body unsent: %s, want 413", resp.Status)
	}
	if entries, _ := os.ReadDir(filepath.Join(s.storage, "_staging")); len(entries) != 0 {
		t.Fatalf("an upload refused by its declared size was staged: %v", entries)
	}

	// No Content-Length: the cap has to be enforced on the stream. What is in
	// flight in the socket buffers when the server stops reading is sent
	// too; macOS buffers more (CI: 6.3 MiB over the cap). The client sends
	// up to 2 MiB more than that slack, so going over it can be seen.
	slack := int64(6 << 20)
	if runtime.GOOS == "darwin" {
		slack = 12 << 20
	}
	pr, pw := io.Pipe()
	var sent atomic.Int64
	go func() {
		buf := make([]byte, 1<<20)
		rand.Read(buf) //nolint:errcheck,gosec
		for sent.Load() < pack.MaxTarballBytes+slack+(2<<20) {
			n, err := pw.Write(buf)
			sent.Add(int64(n))
			if err != nil {
				return
			}
		}
		pw.Close() //nolint:errcheck,gosec
	}()
	req, err := http.NewRequest(http.MethodPut, s.url()+"/v1/packs/team/api/1.0.0", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+adminToken)
	hresp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
	pr.Close() //nolint:errcheck,gosec
	if err != nil {
		t.Fatalf("chunked oversized upload: %v", err)
	}
	hresp.Body.Close() //nolint:errcheck,gosec
	if hresp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("a chunked upload of more than %d bytes: %s, want 413", pack.MaxTarballBytes, hresp.Status)
	}
	if got := sent.Load(); got > pack.MaxTarballBytes+slack {
		t.Errorf("the server read %d bytes of an upload capped at %d before refusing it", got, pack.MaxTarballBytes)
	}
	waitFor(t, "staging to be cleaned up", func() bool {
		entries, _ := os.ReadDir(filepath.Join(s.storage, "_staging"))
		return len(entries) == 0
	})
	if _, err := os.Stat(filepath.Join(s.storage, "v1")); !os.IsNotExist(err) {
		t.Fatalf("an oversized upload left something published: %v", err)
	}
	if got := metricValue(gatherMetrics(t, s.srv), `mockly_registry_publishes_total{result="too_large"}`); got != 2 {
		t.Errorf(`publishes_total{result="too_large"} = %v, want 2`, got)
	}
}

// uploadCutOff starts a 1 MiB upload against a server with the given rules,
// feeds it with feed (which returns when the connection breaks or it has
// nothing more to send) and returns the server's answer.
func uploadCutOff(t *testing.T, idle, window time.Duration, minRate int64, maxUpload time.Duration, feed func(net.Conn)) (*served, *http.Response, time.Duration) {
	t.Helper()
	s := serveWith(t, nil, func(srv *registry.Server) { srv.SetTransferRules(idle, window, minRate, maxUpload) })
	conn, br := rawPut(t, s.addr, "/v1/packs/team/api/1.0.0", adminToken, 1<<20, false)
	start := time.Now()
	go feed(conn)
	resp := readResponse(t, conn, br, 10*time.Second)
	took := time.Since(start)
	waitFor(t, "staging to be cleaned up", func() bool {
		entries, _ := os.ReadDir(filepath.Join(s.storage, "_staging"))
		return len(entries) == 0
	})
	return s, resp, took
}

// drip writes one byte every interval until the connection breaks.
func drip(interval time.Duration) func(net.Conn) {
	return func(conn net.Conn) {
		for {
			if _, err := conn.Write([]byte{'x'}); err != nil {
				return
			}
			time.Sleep(interval)
		}
	}
}

// TestStalledUploadIsCutOff: an upload that stops delivering bytes is
// answered 408 after the idle timeout, not held open.
func TestStalledUploadIsCutOff(t *testing.T) {
	s, resp, took := uploadCutOff(t, 300*time.Millisecond, time.Hour, 0, 0, func(conn net.Conn) {
		conn.Write(make([]byte, 64<<10)) //nolint:errcheck,gosec // and then nothing
	})
	if resp.StatusCode != http.StatusRequestTimeout || !strings.Contains(bodyOf(resp), "no data received") {
		t.Fatalf("a stalled upload: %s %s, want 408", resp.Status, bodyOf(resp))
	}
	if took < 250*time.Millisecond || took > 5*time.Second {
		t.Errorf("a stalled upload was cut off after %s with a 300ms idle timeout", took)
	}
	for series, want := range map[string]float64{
		`mockly_registry_transfers_aborted_total{direction="upload",reason="idle"}`: 1,
		`mockly_registry_publishes_total{result="timeout"}`:                         1,
	} {
		if got := metricValue(gatherMetrics(t, s.srv), series); got != want {
			t.Errorf("%s = %v, want %v", series, got, want)
		}
	}
}

// TestTrickledUploadIsCutOff is the regression test for the one-byte-every-
// five-seconds upload: it never trips the idle timeout, and used to hold an
// upload (and, at shutdown, the whole server) for as long as it liked.
func TestTrickledUploadIsCutOff(t *testing.T) {
	s, resp, took := uploadCutOff(t, 10*time.Second, 400*time.Millisecond, 64<<10, 0, drip(50*time.Millisecond))
	if resp.StatusCode != http.StatusRequestTimeout || !strings.Contains(bodyOf(resp), "minimum") {
		t.Fatalf("a trickled upload: %s %s, want 408 naming the minimum rate", resp.Status, bodyOf(resp))
	}
	if took > 5*time.Second {
		t.Errorf("a trickled upload was cut off after %s with a 400ms rate window", took)
	}
	if got := metricValue(gatherMetrics(t, s.srv), `mockly_registry_transfers_aborted_total{direction="upload",reason="slow"}`); got != 1 {
		t.Errorf("transfers_aborted_total{upload,slow} = %v, want 1", got)
	}
}

// TestUploadDurationCap: however steadily an upload moves, it has a total
// wall-clock limit (max_upload_duration).
func TestUploadDurationCap(t *testing.T) {
	s, resp, took := uploadCutOff(t, 10*time.Second, time.Hour, 0, 500*time.Millisecond, drip(20*time.Millisecond))
	if resp.StatusCode != http.StatusRequestTimeout || !strings.Contains(bodyOf(resp), "longer than the registry allows") {
		t.Fatalf("an upload over max_upload_duration: %s %s, want 408", resp.Status, bodyOf(resp))
	}
	if took < 400*time.Millisecond || took > 5*time.Second {
		t.Errorf("an upload was cut off after %s with a 500ms duration cap", took)
	}
	if got := metricValue(gatherMetrics(t, s.srv), `mockly_registry_transfers_aborted_total{direction="upload",reason="duration"}`); got != 1 {
		t.Errorf("transfers_aborted_total{upload,duration} = %v, want 1", got)
	}
}

// TestAbandonedUploadIsTheClientsFault: a client that drops the connection
// part-way through an upload is not a server error — not a 5xx in the
// metrics, not an ERROR in the log.
func TestAbandonedUploadIsTheClientsFault(t *testing.T) {
	s := serve(t, nil)
	conn, _ := rawPut(t, s.addr, "/v1/packs/team/api/1.0.0", adminToken, 1<<20, false)
	if _, err := conn.Write(make([]byte, 64<<10)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the upload to start arriving", s.uploading)
	conn.Close() //nolint:errcheck,gosec
	waitFor(t, "the publish to be accounted for", func() bool {
		return metricValue(gatherMetrics(t, s.srv), `mockly_registry_publishes_total{result="invalid"}`) == 1
	})
	exposition := gatherMetrics(t, s.srv)
	if got := metricValue(exposition, `mockly_registry_publishes_total{result="error"}`); got > 0 {
		t.Errorf(`an abandoned upload was counted as publishes_total{result="error"}`)
	}
	if strings.Contains(exposition, `status="500"`) {
		t.Errorf("an abandoned upload was answered 500:\n%s", grepLines(exposition, `status="5`))
	}
	if strings.Contains(s.logs.String(), `"level":"ERROR"`) {
		t.Errorf("an abandoned upload logged an error:\n%s", s.logs.String())
	}
	if entries, _ := os.ReadDir(filepath.Join(s.storage, "_staging")); len(entries) != 0 {
		t.Errorf("an abandoned upload stayed in staging: %v", entries)
	}
}

// TestPublishIsAnsweredHoweverLongTheStoreTook is the regression test for a
// publish that succeeded without the client ever hearing about it: the
// response's write deadline was set when the upload ended, before the pack
// was validated and stored, so a store that took longer than the deadline
// (a large pack, or a queue of them — 1500 junk uploads did it for every
// other publisher) wrote its 201 into a dead connection.
func TestPublishIsAnsweredHoweverLongTheStoreTook(t *testing.T) {
	const idle = 200 * time.Millisecond
	s := serveWith(t, nil, func(srv *registry.Server) { srv.SetTransferRules(idle, time.Hour, 0, 0) })
	ref := s.ref("team/api:1.0.0")
	tarball := filepath.Join(t.TempDir(), "pack.tar.gz")
	if err := os.WriteFile(tarball, buildPack(t, ref, "v1", "d"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The store has to wait: something else holds the pack.
	unlock := s.srv.LockPack("team/api")
	type answer struct {
		status int
		body   string
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		status, body, err := putFile(s.addr, "team/api/1.0.0", adminToken, tarball)
		done <- answer{status, body, err}
	}()
	waitFor(t, "the upload to have arrived in full", func() bool {
		mine, _ := os.Stat(tarball)
		return stagedFileSize(s.storage) == mine.Size()
	})
	time.Sleep(5 * idle) // several write deadlines' worth of waiting to be stored
	select {
	case a := <-done:
		t.Fatalf("the publish was answered (%d, %v) while its store was still waiting", a.status, a.err)
	default:
	}
	unlock()
	select {
	case a := <-done:
		if a.err != nil || a.status != http.StatusCreated {
			t.Fatalf("a publish whose store took %s (write deadline %s): status %d, err %v, body %s — want 201", 5*idle, idle, a.status, a.err, a.body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the publish was never answered")
	}
	// Meanwhile another pack was not held up by this one's lock.
	unlock = s.srv.LockPack("team/api")
	defer unlock()
	other := s.ref("team/other:1.0.0")
	c := pack.NewClient()
	c.Token = func(context.Context, string) (string, error) { return adminToken, nil }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, created, err := c.Publish(ctx, other, buildPack(t, other, "v1", "d")); err != nil || !created {
		t.Fatalf("publishing another pack while one pack's store is held up: created=%v err=%v — publishes to different packs must not wait for each other", created, err)
	}
}

// TestStoreUploadRefusesAStagedFileThatChanged: what is published must be
// what was received. The digest computed as the upload arrived goes with it
// to the store, which refuses a staged file that no longer has it.
func TestStoreUploadRefusesAStagedFileThatChanged(t *testing.T) {
	s := newServer(t, nil)
	ref := s.ref("team/api:1.0.0")
	tarball := buildPack(t, ref, "v1", "d")
	other := buildPack(t, ref, "something else entirely", "d")
	staged := filepath.Join(s.storage, "_staging", "upload-test")
	if err := os.WriteFile(staged, other, 0o600); err != nil {
		t.Fatal(err)
	}
	// The digest of what "arrived"; the file holds other (valid) bytes.
	_, _, err := s.srv.StoreUpload(ref, staged, hexSHA256(string(tarball)), int64(len(tarball)))
	if err == nil || errors.Is(err, pack.ErrInvalidPack) || !strings.Contains(err.Error(), "not the tarball that was received") {
		t.Fatalf("storing a staged file that changed: err = %v, want a plain (500) error saying so", err)
	}
	if _, statErr := os.Stat(filepath.Join(s.storage, "v1")); !os.IsNotExist(statErr) {
		t.Fatalf("a staged file that changed was published: %v", statErr)
	}
	// With the right digest the same call stores it.
	if _, existed, err := s.srv.StoreUpload(ref, staged, hexSHA256(string(other)), int64(len(other))); err != nil || existed {
		t.Fatalf("storing an intact staged file: existed=%v err=%v", existed, err)
	}
}
