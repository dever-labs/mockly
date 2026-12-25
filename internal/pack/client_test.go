package pack_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
	c.Token = func(string) (string, error) { return "s3cret", nil }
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
