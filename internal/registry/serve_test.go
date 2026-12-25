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
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
	"github.com/dever-labs/mockly/internal/registry"
)

// served is a registry running through Serve on a real listener.
type served struct {
	t       *testing.T
	addr    string
	storage string
	stop    context.CancelFunc
	done    chan error
}

func serve(t *testing.T, mutate func(*registry.Config)) *served {
	t.Helper()
	t.Setenv("TEST_ADMIN_TOKEN", adminToken)
	cfg := registry.Config{
		Storage: t.TempDir(),
		Tokens:  []registry.TokenConfig{{Name: "admin", Env: "TEST_ADMIN_TOKEN", Publish: []string{"*"}}},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	srv, err := registry.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &served{t: t, addr: ln.Addr().String(), storage: cfg.Storage, stop: cancel, done: make(chan error, 1)}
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

// TestShutdownDrainsAnUploadInFlight: after the stop signal the server
// accepts nothing new, lets the upload in progress finish and be published,
// and returns nil (exit 0).
func TestShutdownDrainsAnUploadInFlight(t *testing.T) {
	s := serve(t, nil)
	ref, err := pack.ParseReference(s.addr + "/team/api:1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	tarball := buildPack(t, ref, "v1", "d")
	half := len(tarball) / 2

	body, status := s.upload("team/api/1.0.0", len(tarball))
	if _, err := body.Write(tarball[:half]); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the upload to start arriving", s.uploading)

	s.stop() // SIGTERM
	waitFor(t, "the listener to close", func() bool {
		conn, err := net.DialTimeout("tcp", s.addr, time.Second)
		if err == nil {
			conn.Close() //nolint:errcheck,gosec
		}
		return err != nil
	})
	select {
	case err := <-s.done:
		t.Fatalf("Serve returned (%v) with an upload still in flight", err)
	case <-time.After(200 * time.Millisecond):
	}

	if _, err := body.Write(tarball[half:]); err != nil {
		t.Fatal(err)
	}
	body.Close() //nolint:errcheck,gosec
	if got := <-status; got != http.StatusCreated {
		t.Fatalf("the in-flight upload finished with status %d, want 201", got)
	}
	if err := s.wait(); err != nil {
		t.Fatalf("Serve after a clean drain: %v, want nil", err)
	}
	if _, err := os.Stat(filepath.Join(s.storage, "v1", "packs", "team", "api", "1.0.0", "pack.tar.gz")); err != nil {
		t.Fatalf("the drained upload was not published: %v", err)
	}
	// The storage directory was released.
	again, err := registry.New(registry.Config{Storage: s.storage}, nil)
	if err != nil {
		t.Fatalf("storage still held after shutdown: %v", err)
	}
	again.Close()
}

// TestShutdownGracePeriodIsEnforced: an upload that doesn't finish within
// shutdown_grace is cut off and Serve reports it (exit non-zero).
func TestShutdownGracePeriodIsEnforced(t *testing.T) {
	s := serve(t, func(c *registry.Config) { c.ShutdownGrace = 150 * time.Millisecond })
	body, status := s.upload("team/api/1.0.0", 1<<20)
	if _, err := body.Write(make([]byte, 64<<10)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the upload to start arriving", s.uploading)

	start := time.Now()
	s.stop()
	err := s.wait()
	if err == nil || !strings.Contains(err.Error(), "grace period") {
		t.Fatalf("Serve with an upload stuck past the grace period: err = %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("shutdown took %s with a 150ms grace period", took)
	}
	body.Close() //nolint:errcheck,gosec // the client gives up on the rest
	if got := <-status; got == http.StatusCreated {
		t.Fatal("the cut-off upload was reported as published")
	}
	if _, err := os.Stat(filepath.Join(s.storage, "v1")); !os.IsNotExist(err) {
		t.Fatalf("a cut-off upload left something published: %v", err)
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
