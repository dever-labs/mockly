package pack_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// documentServer answers each path in docs with its body, and 404 otherwise.
func documentServer(t *testing.T, docs map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := docs[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(body)) //nolint:errcheck,gosec // test server
	}))
	t.Cleanup(srv.Close)
	return srv
}

const testTarballDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func servedManifest(name, tag string) string {
	return `{"schema_version":1,"name":"` + name + `","tag":"` + tag + `","entrypoint":"mockly.yaml","tarball":{"sha256":"` + testTarballDigest + `","size_bytes":1}}`
}

// TestFetchManifestChecksTheServedIdentity: a manifest.json about another
// pack, or another version of this one, is refused rather than trusted.
func TestFetchManifestChecksTheServedIdentity(t *testing.T) {
	ref := mustRef(t, "reg.example/team/a")
	for name, tc := range map[string]struct {
		body, want string
	}{
		"right pack":    {servedManifest("team/a", "1.0.0"), ""},
		"other pack":    {servedManifest("team/b", "1.0.0"), "reg.example served a manifest for team/b:1.0.0 when asked for team/a:1.0.0"},
		"other version": {servedManifest("team/a", "1.0.1"), "served a manifest for team/a:1.0.1 when asked for team/a:1.0.0"},
		"no tarball":    {`{"schema_version":1,"name":"team/a","tag":"1.0.0","entrypoint":"mockly.yaml"}`, "has no tarball digest"},
		"empty digest":  {`{"schema_version":1,"name":"team/a","tag":"1.0.0","entrypoint":"mockly.yaml","tarball":{"sha256":"","size_bytes":1}}`, "has no tarball digest"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := documentServer(t, map[string]string{"/v1/packs/team/a/1.0.0/manifest.json": tc.body})
			m, raw, err := clientFor(srv).FetchManifest(context.Background(), ref, "1.0.0")
			if tc.want == "" {
				if err != nil || m.Name != "team/a" || string(raw) != tc.body {
					t.Fatalf("FetchManifest = %+v, %q, %v", m, raw, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if m != nil || raw != nil {
				t.Fatalf("a refused manifest was returned: %+v, %q", m, raw)
			}
		})
	}
}

// TestFetchInfoChecksTheServedIdentity is TestFetchManifestChecksTheServedIdentity
// for info.json.
func TestFetchInfoChecksTheServedIdentity(t *testing.T) {
	ref := mustRef(t, "reg.example/team/a")
	for name, tc := range map[string]struct {
		body, want string
	}{
		"right pack":    {`{"schema_version":1,"name":"team/a","tag":"1.0.0","description":"d"}`, ""},
		"other pack":    {`{"schema_version":1,"name":"team/b","tag":"1.0.0"}`, "reg.example served info for team/b:1.0.0 when asked for team/a:1.0.0"},
		"other version": {`{"schema_version":1,"name":"team/a","tag":"2.0.0"}`, "served info for team/a:2.0.0 when asked for team/a:1.0.0"},
		"bad schema":    {`{"schema_version":7,"name":"team/a","tag":"1.0.0"}`, "unsupported schema_version 7"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := documentServer(t, map[string]string{"/v1/packs/team/a/1.0.0/info.json": tc.body})
			info, raw, err := clientFor(srv).FetchInfo(context.Background(), ref, "1.0.0")
			if tc.want == "" {
				if err != nil || info.Description != "d" || string(raw) != tc.body {
					t.Fatalf("FetchInfo = %+v, %q, %v", info, raw, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if info != nil || raw != nil {
				t.Fatalf("refused info was returned: %+v, %q", info, raw)
			}
		})
	}

	srv := documentServer(t, nil)
	if _, _, err := clientFor(srv).FetchInfo(context.Background(), ref, "1.0.0"); !errors.Is(err, pack.ErrNotFound) {
		t.Fatalf("missing info.json: err = %v, want ErrNotFound", err)
	}
}

// serveAs makes the registry answer for to (a version directory and an
// index naming it) with exactly what it stores for from — another pack's
// manifest and tarball, or another version's.
func (r *testRegistry) serveAs(from, to string) {
	r.t.Helper()
	for _, file := range []string{"manifest.json", "info.json", pack.TarballName} {
		data, err := os.ReadFile(r.versionFile(from, file))
		if err != nil {
			r.t.Fatal(err)
		}
		writeFile(r.t, r.versionFile(to, file), string(data))
	}
	name, tag, _ := strings.Cut(to, ":")
	writeFile(r.t, filepath.Join(r.layout.Root, "v1/packs", name, "index.json"),
		`{"schema_version":1,"name":"`+name+`","latest":"`+tag+`","versions":[{"tag":"`+tag+`","published_at":"2026-01-01T00:00:00Z","sha256":"`+testTarballDigest+`"}]}`)
}

// TestInstallRefusesAManifestForAnotherPack: a registry that answers
// team/a:1.0.0 with team/b's manifest gets no further than the manifest —
// nothing is downloaded, cached or pinned — whether the pack is new, asked
// for by range, or already in mockly.lock.
func TestInstallRefusesAManifestForAnotherPack(t *testing.T) {
	for name, tc := range map[string]struct {
		from, to, ask string
		locked        bool
		want          string
	}{
		"other pack":            {"team/b:1.0.0", "team/a:1.0.0", "team/a:1.0.0", false, "served a manifest for team/b:1.0.0 when asked for team/a:1.0.0"},
		"other pack, by range":  {"team/b:1.0.0", "team/a:1.0.0", "team/a:^1.0.0", false, "served a manifest for team/b:1.0.0 when asked for team/a:1.0.0"},
		"other version":         {"team/a:1.0.0", "team/a:1.0.1", "team/a:1.0.1", false, "served a manifest for team/a:1.0.0 when asked for team/a:1.0.1"},
		"other pack, when lock": {"team/b:1.0.0", "team/a:1.0.0", "team/a:1.0.0", true, "served a manifest for team/b:1.0.0 when asked for team/a:1.0.0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
			reg := newTestRegistry(t)
			reg.publish(tc.from, "body", 8080)
			reg.serveAs(tc.from, tc.to)
			reg.reset()

			var lock *pack.LockFile
			if tc.locked {
				// Pinned without a manifest digest (as an early version wrote
				// it), so the served manifest is parsed rather than refused
				// on its digest first.
				lock = &pack.LockFile{Version: pack.LockVersion}
				lock.Upsert(pack.LockEntry{
					Ref: reg.host + "/team/a", Tag: "1.0.0", ResolvedTag: "1.0.0",
					Integrity: pack.FormatIntegrity(testTarballDigest),
				})
			}
			got, newLock, err := installer(t).Install(context.Background(), specs(reg.ref(tc.ask)), lock, pack.InstallOptions{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if got != nil || newLock != nil {
				t.Fatalf("a refused install returned packs %v and lock %+v", got, newLock)
			}
			if n := reg.count(pack.TarballName); n != 0 {
				t.Fatalf("%d tarball downloads after the manifest was refused", n)
			}
			if n := cacheEntries(t); n != 0 {
				t.Fatalf("cache has %d entries after a refused manifest", n)
			}
		})
	}
}

// TestWhoAmIAnswers: what each kind of /v1/auth/whoami answer becomes.
func TestWhoAmIAnswers(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		check  func(*pack.Identity, error) bool
	}{
		"identity": {200, `{"name":"ci","publish":["team/*"]}`, func(id *pack.Identity, err error) bool {
			return err == nil && id.Name == "ci" && len(id.Publish) == 1 && id.Publish[0] == "team/*"
		}},
		"not found": {404, `not here`, func(id *pack.Identity, err error) bool {
			return id == nil && errors.Is(err, pack.ErrNoWhoAmI)
		}},
		"method not allowed": {405, ``, func(id *pack.Identity, err error) bool {
			return id == nil && errors.Is(err, pack.ErrNoWhoAmI)
		}},
		"bad JSON": {200, `<html>`, func(id *pack.Identity, err error) bool {
			return id == nil && err != nil && strings.Contains(err.Error(), "parsing whoami from reg.example")
		}},
		"rejected": {401, `{"error":"bad token"}`, func(id *pack.Identity, err error) bool {
			var se *pack.StatusError
			return id == nil && errors.As(err, &se) && se.Status == 401 && !errors.Is(err, pack.ErrNoWhoAmI)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			var gotAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				if r.URL.Path != "/v1/auth/whoami" {
					http.NotFound(w, r)
					return
				}
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body)) //nolint:errcheck,gosec // test server
			}))
			t.Cleanup(srv.Close)
			id, err := clientFor(srv).WhoAmI(context.Background(), "reg.example", "given")
			if !tc.check(id, err) {
				t.Fatalf("WhoAmI = %+v, %v", id, err)
			}
			if gotAuth != "Bearer given" {
				t.Fatalf("Authorization = %q, want the token passed in, not the client's own", gotAuth)
			}
		})
	}
}
