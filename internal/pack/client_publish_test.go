package pack_test

import (
	"bytes"
	"context"
	"errors"
	"io"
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

// captureWarnings collects pack.Warning messages instead of printing them.
func captureWarnings(t *testing.T) *[]string {
	t.Helper()
	var mu sync.Mutex
	var got []string
	prev := pack.Warning
	pack.Warning = func(msg string) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, msg)
	}
	t.Cleanup(func() { pack.Warning = prev })
	return &got
}

// TestPublishIsNeverRedirected is the regression test for an upload being
// replayed to wherever a 307 or 308 pointed: the token was dropped on the
// way to another origin, but the pack itself — the request body — went
// there all the same.
func TestPublishIsNeverRedirected(t *testing.T) {
	var elsewhereHits atomic.Int32
	var elsewhereBytes atomic.Int64
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhereHits.Add(1)
		n, _ := io.Copy(io.Discard, r.Body)
		elsewhereBytes.Add(n)
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"schema_version":1,"name":"team/api","tag":"1.0.0"}`) //nolint:errcheck,gosec
	}))
	defer elsewhere.Close()

	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect, http.StatusFound, http.StatusMovedPermanently} {
		for name, target := range map[string]func(self string) string{
			"another origin":  func(string) string { return elsewhere.URL },
			"the same origin": func(self string) string { return self + "/moved" },
		} {
			var registryPuts atomic.Int32
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/moved") {
					elsewhereHits.Add(1)
					return
				}
				registryPuts.Add(1)
				http.Redirect(w, r, target(srv.URL)+r.URL.Path, status)
			}))
			c := clientFor(srv)
			ref := mustRef(t, "reg.example/team/api:1.0.0")
			p := filepath.Join(t.TempDir(), "pack.tar.gz")
			if err := os.WriteFile(p, bytes.Repeat([]byte("pack bytes "), 1<<12), 0o600); err != nil {
				t.Fatal(err)
			}
			_, _, err := c.PublishFile(context.Background(), ref, p)
			srv.Close()
			if err == nil {
				t.Fatalf("%d to %s: the publish reported success", status, name)
			}
			if !strings.Contains(err.Error(), "redirected the upload") || !strings.Contains(err.Error(), strings.TrimPrefix(target(srv.URL), "http://")) {
				t.Errorf("%d to %s: err = %v, want one naming where the upload was redirected to", status, name, err)
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("%d to %s: the error contains the token: %v", status, name, err)
			}
			if got := registryPuts.Load(); got != 1 {
				t.Errorf("%d to %s: the registry got %d requests, want 1", status, name, got)
			}
		}
	}
	if elsewhereHits.Load() != 0 || elsewhereBytes.Load() != 0 {
		t.Fatalf("a redirected upload was followed: %d request(s) and %d bytes of the pack arrived at the redirect's target", elsewhereHits.Load(), elsewhereBytes.Load())
	}

	// Reads are still redirected (a registry fronted by a CDN).
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/cdn") {
			io.WriteString(w, testIndexJSON) //nolint:errcheck,gosec
			return
		}
		http.Redirect(w, r, "/cdn"+r.URL.Path, http.StatusFound)
	}))
	defer redirecting.Close()
	if _, err := clientFor(redirecting).FetchIndex(context.Background(), mustRef(t, "reg.example/team/api")); err != nil {
		t.Fatalf("a redirected read: %v", err)
	}
}

// TestPublishWaitsForABusyRegistry: a registry that answers "not now" — 429
// (no upload slot free) or 503 with Retry-After (it is restarting) — is
// asked again after the wait it names, since publishing is idempotent; one
// that keeps saying so is given up on, and any other failure is not retried.
func TestPublishWaitsForABusyRegistry(t *testing.T) {
	const okManifest = `{"schema_version":1,"name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{},"tarball":{"sha256":"00","size_bytes":3}}`
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	serve := func(answers ...func(w http.ResponseWriter)) (*pack.Client, *atomic.Int32, *atomic.Int64) {
		var calls atomic.Int32
		var received atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := int(calls.Add(1))
			if n > len(answers) {
				n = len(answers)
			}
			if r.Header.Get("Expect") == "" {
				t.Error("the upload was sent without Expect: 100-continue")
			}
			answer := answers[n-1]
			// Refusals don't read the body; only the success does.
			rec := httptest.NewRecorder()
			answer(rec)
			if rec.Code < 300 {
				m, _ := io.Copy(io.Discard, r.Body)
				received.Add(m)
			}
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			w.WriteHeader(rec.Code)
			w.Write(rec.Body.Bytes()) //nolint:errcheck,gosec
		}))
		t.Cleanup(srv.Close)
		return clientFor(srv), &calls, &received
	}
	busy := func(status int, retryAfter string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			io.WriteString(w, `{"error":"too many uploads in progress"}`) //nolint:errcheck,gosec
		}
	}
	created := func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, okManifest) //nolint:errcheck,gosec
	}
	body := []byte("abc")

	t.Run("429 then 503, then accepted", func(t *testing.T) {
		warnings := captureWarnings(t)
		c, calls, received := serve(busy(http.StatusTooManyRequests, "0"), busy(http.StatusServiceUnavailable, "0"), created)
		m, isNew, err := c.Publish(context.Background(), ref, body)
		if err != nil || !isNew || m.Tag != "1.0.0" {
			t.Fatalf("publish to a registry that was busy twice: %+v, %v, %v", m, isNew, err)
		}
		if calls.Load() != 3 || received.Load() != int64(len(body)) {
			t.Fatalf("%d requests, %d body bytes received; want 3 requests and the body once", calls.Load(), received.Load())
		}
		if len(*warnings) != 2 || !strings.Contains((*warnings)[0], "busy") || !strings.Contains((*warnings)[0], "too many uploads") {
			t.Errorf("warnings = %q, want one per wait saying why", *warnings)
		}
	})
	t.Run("the wait is the registry's Retry-After", func(t *testing.T) {
		captureWarnings(t)
		c, _, _ := serve(busy(http.StatusTooManyRequests, "1"), created)
		start := time.Now()
		if _, _, err := c.Publish(context.Background(), ref, body); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took < 900*time.Millisecond || took > 10*time.Second {
			t.Fatalf("publish after Retry-After: 1 took %s", took)
		}
		// And it ends with the caller's context.
		c, _, _ = serve(busy(http.StatusTooManyRequests, "30"), created)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start = time.Now()
		if _, _, err := c.Publish(ctx, ref, body); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("publish waiting on Retry-After: 30 with a 200ms context: err = %v", err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("the wait outlived its context by %s", took)
		}
	})
	t.Run("gives up", func(t *testing.T) {
		captureWarnings(t)
		c, calls, _ := serve(busy(http.StatusTooManyRequests, "0"))
		c.MaxPublishAttempts = 4
		_, _, err := c.Publish(context.Background(), ref, body)
		var se *pack.StatusError
		if !errors.As(err, &se) || se.Status != http.StatusTooManyRequests || !strings.Contains(err.Error(), "busy") {
			t.Fatalf("publish to a registry that stays busy: err = %v, want its 429", err)
		}
		if calls.Load() != 4 {
			t.Fatalf("%d requests, want 4 (MaxPublishAttempts)", calls.Load())
		}
	})
	t.Run("not everything is retried", func(t *testing.T) {
		warnings := captureWarnings(t)
		for name, answer := range map[string]func(http.ResponseWriter){
			"503 without Retry-After": busy(http.StatusServiceUnavailable, ""),
			"500":                     busy(http.StatusInternalServerError, "0"),
			"507":                     busy(http.StatusInsufficientStorage, "0"),
			"400":                     busy(http.StatusBadRequest, "0"),
			"409":                     busy(http.StatusConflict, "0"),
		} {
			c, calls, _ := serve(answer, created)
			if _, _, err := c.Publish(context.Background(), ref, body); err == nil {
				t.Errorf("%s: the publish succeeded", name)
			}
			if calls.Load() != 1 {
				t.Errorf("%s: %d requests, want 1", name, calls.Load())
			}
		}
		if len(*warnings) != 0 {
			t.Errorf("warnings = %q", *warnings)
		}
	})
}

// TestStatusErrorsSayWhoseProblemItIs: the registry's refusals that are
// about its own state read as that.
func TestStatusErrorsSayWhoseProblemItIs(t *testing.T) {
	for status, want := range map[int]string{
		http.StatusTooManyRequests:       "is busy",
		http.StatusInsufficientStorage:   "operator has to make room",
		http.StatusServiceUnavailable:    "can't take this right now",
		http.StatusRequestTimeout:        "refused the request (408)",
		http.StatusRequestEntityTooLarge: "refused the request (413)",
		http.StatusUnauthorized:          pack.TokenEnvVar("mockly-packs.dever.dk"),
		http.StatusForbidden:             "isn't allowed",
	} {
		err := &pack.StatusError{URL: "https://mockly-packs.dever.dk/v1/x", Host: "mockly-packs.dever.dk", Status: status, Detail: "the registry's own words"}
		if msg := err.Error(); !strings.Contains(msg, want) || !strings.Contains(msg, "the registry's own words") {
			t.Errorf("%d: %q, want it to contain %q and the registry's message", status, msg, want)
		}
	}
	if got := pack.TokenEnvVar("mockly-packs.dever.dk"); got != "MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK" {
		t.Errorf("TokenEnvVar(mockly-packs.dever.dk) = %s", got)
	}
}
