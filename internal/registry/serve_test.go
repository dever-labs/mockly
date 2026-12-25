package registry_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

// served is a registry running through Serve on a real listener.
type served struct {
	t       *testing.T
	srv     *registry.Server
	addr    string
	storage string
	logs    *syncBuffer // JSON
	stop    context.CancelFunc
	done    chan error
}

func serve(t *testing.T, mutate func(*registry.Config)) *served {
	t.Helper()
	return serveWith(t, mutate, nil)
}

// serveWith is serve with a chance to adjust the Server (its test hooks)
// before it starts serving.
func serveWith(t *testing.T, mutate func(*registry.Config), prepare func(*registry.Server)) *served {
	t.Helper()
	t.Setenv("TEST_ADMIN_TOKEN", adminToken)
	t.Setenv("TEST_TEAM_TOKEN", teamToken)
	cfg := registry.Config{
		Storage:       t.TempDir(),
		MetricsListen: registry.MetricsOnMain,
		LogFormat:     "json",
		Tokens: []registry.TokenConfig{
			{Name: "admin", Env: "TEST_ADMIN_TOKEN", Publish: []string{"*"}},
			{Name: "team", Env: "TEST_TEAM_TOKEN", Publish: []string{"team", "team-*"}},
		},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	logs := &syncBuffer{}
	log, err := registry.NewLogger(cfg, logs)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := registry.New(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	if prepare != nil {
		prepare(srv)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &served{t: t, srv: srv, addr: ln.Addr().String(), storage: cfg.Storage, logs: logs, stop: cancel, done: make(chan error, 1)}
	go func() { s.done <- srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-s.done:
		case <-time.After(10 * time.Second):
			t.Error("Serve did not return")
		}
	})
	return s
}

// url is the server's base URL.
func (s *served) url() string { return "http://" + s.addr }

// get fetches path anonymously.
func (s *served) get(path string) (*http.Response, []byte) {
	s.t.Helper()
	resp, err := http.Get(s.url() + path)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close() //nolint:errcheck
	body, _ := io.ReadAll(resp.Body)
	return resp, body
}

// metric returns the value of the metrics line starting with series, or -1
// if there is none.
func (s *served) metric(series string) float64 {
	s.t.Helper()
	_, body := s.get("/metrics")
	return metricValue(string(body), series)
}

// metricValue finds "series value" in a Prometheus text exposition.
func metricValue(exposition, series string) float64 {
	for _, line := range strings.Split(exposition, "\n") {
		if rest, ok := strings.CutPrefix(line, series+" "); ok {
			if v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64); err == nil {
				return v
			}
		}
	}
	return -1
}

// ref parses a reference on this server.
func (s *served) ref(str string) pack.Reference {
	s.t.Helper()
	r, err := pack.ParseReference(s.addr + "/" + str)
	if err != nil {
		s.t.Fatal(err)
	}
	return r
}

// publish publishes a freshly built pack as ref with the admin token.
func (s *served) publish(refStr, body string) pack.Reference {
	s.t.Helper()
	ref := s.ref(refStr)
	c := pack.NewClient()
	c.Token = func(context.Context, string) (string, error) { return adminToken, nil }
	if _, _, err := c.Publish(context.Background(), ref, buildPack(s.t, ref, body, "d")); err != nil {
		s.t.Fatalf("publish %s: %v", refStr, err)
	}
	return ref
}

// wait returns Serve's result (once: later calls get nil at cleanup).
func (s *served) wait() error {
	s.t.Helper()
	select {
	case err := <-s.done:
		s.done <- nil
		return err
	case <-time.After(10 * time.Second):
		s.t.Fatal("Serve did not return")
		return nil
	}
}

// upload starts a publish whose body the test feeds by hand, and returns the
// writer for it and a channel delivering the response status (0 on error).
func (s *served) upload(refPath string, size int) (*io.PipeWriter, <-chan int) {
	s.t.Helper()
	pr, pw := io.Pipe()
	req, err := http.NewRequest(http.MethodPut, "http://"+s.addr+"/v1/packs/"+refPath, pr)
	if err != nil {
		s.t.Fatal(err)
	}
	req.ContentLength = int64(size)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	status := make(chan int, 1)
	go func() {
		resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
		if err != nil {
			status <- 0
			return
		}
		io.Copy(io.Discard, resp.Body) //nolint:errcheck,gosec
		resp.Body.Close()              //nolint:errcheck,gosec
		status <- resp.StatusCode
	}()
	return pw, status
}

// uploading reports whether an upload is being received (staged on disk).
func (s *served) uploading() bool {
	entries, _ := os.ReadDir(filepath.Join(s.storage, "_staging"))
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && fi.Size() > 0 {
			return true
		}
	}
	return false
}

// TestShutdownCutsOffAnUploadInFlight: a stop signal does not wait for an
// upload that is still arriving — one slow (or malicious) uploader would
// otherwise turn every rollout into a wait for the whole grace period. The
// upload is answered 503 with Retry-After at once (publishing is idempotent;
// the client retries against the next instance), nothing of it is
// published, and Serve returns nil: a rollout is not an error.
func TestShutdownCutsOffAnUploadInFlight(t *testing.T) {
	s := serve(t, func(c *registry.Config) { c.ShutdownGrace = 20 * time.Second })
	tarball := buildPack(t, s.ref("team/api:1.0.0"), "v1", "d")
	half := len(tarball) / 2

	body, status := s.upload("team/api/1.0.0", len(tarball))
	if _, err := body.Write(tarball[:half]); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the upload to start arriving", s.uploading)

	start := time.Now()
	s.stop() // SIGTERM
	if err := s.wait(); err != nil {
		t.Fatalf("Serve after a shutdown with an upload in flight: %v, want nil (exit 0)", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("shutdown waited %s for an upload in flight (grace period 20s): it must be cut off at once", took)
	}
	body.Close() //nolint:errcheck,gosec
	if got := <-status; got != http.StatusServiceUnavailable {
		t.Fatalf("the interrupted upload was answered %d, want 503", got)
	}
	if _, err := os.Stat(filepath.Join(s.storage, "v1")); !os.IsNotExist(err) {
		t.Fatalf("an interrupted upload left something published: %v", err)
	}
	if !strings.Contains(s.logs.String(), `"uploads_interrupted":1`) || !strings.Contains(s.logs.String(), `"msg":"shutdown complete"`) {
		t.Errorf("the log doesn't account for the shutdown:\n%s", s.logs.String())
	}
	// The storage directory was released.
	again, err := registry.New(registry.Config{Storage: s.storage}, nil)
	if err != nil {
		t.Fatalf("storage still held after shutdown: %v", err)
	}
	again.Close()
}

// TestShutdownAnswersInterruptedUploadsWithRetryAfter: the 503 an
// interrupted upload gets tells the client when to try again, and the
// interruption is counted.
func TestShutdownAnswersInterruptedUploadsWithRetryAfter(t *testing.T) {
	s := serve(t, func(c *registry.Config) { c.ShutdownGrace = 20 * time.Second })
	conn, br := rawPut(t, s.addr, "/v1/packs/team/api/1.0.0", adminToken, 1<<20, false)
	if _, err := conn.Write(make([]byte, 64<<10)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the upload to start arriving", s.uploading)
	s.stop()
	resp := readResponse(t, conn, br, 5*time.Second)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("interrupted upload: %s, Retry-After %q; want 503 with Retry-After", resp.Status, resp.Header.Get("Retry-After"))
	}
	if err := s.wait(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if got := metricValue(gatherMetrics(t, s.srv), `mockly_registry_transfers_aborted_total{direction="upload",reason="shutdown"}`); got != 1 {
		t.Errorf("transfers_aborted_total{upload,shutdown} = %v, want 1", got)
	}
}

// TestShutdownClosesDownloadsAfterTheGracePeriod: a download still running
// when the grace period ends has its connection closed, and Serve still
// returns nil — within the grace period, give or take.
func TestShutdownClosesDownloadsAfterTheGracePeriod(t *testing.T) {
	s := serve(t, func(c *registry.Config) { c.ShutdownGrace = 300 * time.Millisecond })
	bigVersion(t, s.storage, "team/big", "1.0.0", 48<<20)
	// A client that asks for the tarball and then reads nothing.
	conn, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() //nolint:errcheck
	if _, err := io.WriteString(conn, "GET /v1/packs/team/big/1.0.0/pack.tar.gz HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the download to be in progress", func() bool { return s.srv.OpenConnections() == 1 })
	time.Sleep(100 * time.Millisecond)

	start := time.Now()
	s.stop()
	if err := s.wait(); err != nil {
		t.Fatalf("Serve with a download stuck past the grace period: %v, want nil (exit 0)", err)
	}
	if took := time.Since(start); took < 250*time.Millisecond || took > 5*time.Second {
		t.Fatalf("shutdown took %s with a 300ms grace period and a stuck download", took)
	}
	if !strings.Contains(s.logs.String(), "closed the connections still open after the grace period") {
		t.Errorf("no warning about the connections that were closed:\n%s", s.logs.String())
	}
}

// TestShutdownWithIdleConnectionsIsImmediate: keep-alive connections with
// nothing in flight don't hold a shutdown up.
func TestShutdownWithIdleConnectionsIsImmediate(t *testing.T) {
	s := serve(t, func(c *registry.Config) { c.ShutdownGrace = 20 * time.Second })
	client := &http.Client{Transport: &http.Transport{}}
	for range 3 {
		resp, err := client.Get(s.url() + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body) //nolint:errcheck,gosec
		resp.Body.Close()              //nolint:errcheck,gosec
	}
	start := time.Now()
	s.stop()
	if err := s.wait(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("shutdown with only idle connections took %s", took)
	}
}

// selfSignedCert writes a certificate and key for 127.0.0.1 and returns
// their paths and a pool trusting the certificate.
func selfSignedCert(t *testing.T) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "mockly registry test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	return certFile, keyFile, pool
}

func TestServeTLS(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	certFile, keyFile, pool := selfSignedCert(t)
	s := serve(t, func(c *registry.Config) { c.TLS = &registry.TLSConfig{CertFile: certFile, KeyFile: keyFile} })

	// The pack client, over https, trusting the test certificate.
	c := pack.NewClient()
	c.HTTP.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	c.BaseURL = func(host string) string { return "https://" + host }
	c.Token = func(context.Context, string) (string, error) { return adminToken, nil }

	ref, err := pack.ParseReference(s.addr + "/team/api:1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, created, err := c.Publish(ctx, ref, buildPack(t, ref, "v1", "d")); err != nil || !created {
		t.Fatalf("publish over TLS: created=%v err=%v", created, err)
	}
	in := &pack.Installer{Client: c}
	if _, _, err := in.Install(ctx, []pack.Spec{{Ref: ref}}, nil, pack.InstallOptions{}); err != nil {
		t.Fatalf("install over TLS: %v", err)
	}

	// Plain http to the TLS port doesn't get the API.
	resp, err := http.Get("http://" + s.addr + "/healthz")
	if err == nil {
		resp.Body.Close() //nolint:errcheck,gosec
		if resp.StatusCode == http.StatusOK {
			t.Fatal("the TLS listener answered plain http")
		}
	}
}

// TestRunListensOnBothAddresses covers Run: the configured listen address
// and a separate metrics listener, both stopped by cancelling the context.
func TestRunListensOnBothAddresses(t *testing.T) {
	// Two distinct free ports: both are held open until both are known.
	var addrs []string
	var held []net.Listener
	for range 2 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, ln)
		addrs = append(addrs, ln.Addr().String())
	}
	for _, ln := range held {
		ln.Close() //nolint:errcheck,gosec
	}
	addr, metricsAddr := addrs[0], addrs[1]
	srv, err := registry.New(registry.Config{Storage: t.TempDir(), Listen: addr, MetricsListen: metricsAddr}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()

	get := func(url string) int {
		resp, err := http.Get(url)
		if err != nil {
			return 0
		}
		resp.Body.Close() //nolint:errcheck,gosec
		return resp.StatusCode
	}
	waitFor(t, "the registry to listen", func() bool { return get("http://"+addr+"/healthz") == http.StatusOK })
	waitFor(t, "the metrics listener", func() bool { return get("http://"+metricsAddr+"/metrics") == http.StatusOK })
	if got := get("http://" + addr + "/metrics"); got != http.StatusNotFound {
		t.Errorf("GET /metrics on the main listener: %d, want 404 when metrics_listen is set", got)
	}
	if got := get("http://" + metricsAddr + "/v1/search"); got != http.StatusNotFound {
		t.Errorf("the metrics listener serves the API: GET /v1/search = %d", got)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run after cancel: %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
}
