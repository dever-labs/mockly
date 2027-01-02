package mocklydriver

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestAssetName(t *testing.T) {
	// The names goreleaser gives the raw binaries (.goreleaser.yaml:
	// archives name_template "mockly-{{ .Os }}-{{ .Arch }}", formats: [binary]).
	for _, c := range []struct{ goos, goarch, want string }{
		{"linux", "amd64", "mockly-linux-amd64"},
		{"linux", "arm64", "mockly-linux-arm64"},
		{"darwin", "amd64", "mockly-darwin-amd64"},
		{"darwin", "arm64", "mockly-darwin-arm64"},
		{"windows", "amd64", "mockly-windows-amd64.exe"},
		// No windows/arm64 build: Windows on Arm emulates amd64.
		{"windows", "arm64", "mockly-windows-amd64.exe"},
	} {
		got, err := assetName(c.goos, c.goarch)
		if err != nil || got != c.want {
			t.Errorf("assetName(%s, %s) = %q, %v; want %q", c.goos, c.goarch, got, err, c.want)
		}
	}
	for _, c := range [][2]string{{"windows", "386"}, {"freebsd", "amd64"}, {"linux", "386"}} {
		if got, err := assetName(c[0], c[1]); err == nil {
			t.Errorf("assetName(%s, %s) = %q, want an unsupported-platform error", c[0], c[1], got)
		}
	}
}

// releaseServer serves a fake release: files maps a path under the server
// root ("/v1.2.3/mockly-linux-amd64") to its body. It records the paths
// requested.
func releaseServer(t *testing.T, files map[string]string, handlers map[string]http.HandlerFunc) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var requested []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requested = append(requested, r.URL.Path)
		mu.Unlock()
		if h, ok := handlers[r.URL.Path]; ok {
			h(w, r)
			return
		}
		body, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), requested...)
	}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// installEnv clears the environment variables Install reads.
func installEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"MOCKLY_BINARY_PATH", "MOCKLY_NO_INSTALL", "MOCKLY_VERSION", "MOCKLY_DOWNLOAD_BASE_URL"} {
		t.Setenv(k, "")
	}
	// The fake release is served over plain HTTP.
	t.Setenv(allowInsecureEnv, "1")
}

func currentAsset(t *testing.T) string {
	t.Helper()
	asset, err := getAssetName()
	if err != nil {
		t.Skipf("no mockly release for this platform: %v", err)
	}
	return asset
}

// checksums is a checksums.txt in goreleaser's format, with the .deb and
// .rpm entries that share the binary's name prefix.
func checksums(asset, binary string) string {
	return fmt.Sprintf("%s  %s.deb\n%s  %s\n%s  %s.rpm\n",
		sha256Hex("deb"), asset, sha256Hex(binary), asset, sha256Hex("rpm"), asset)
}

func binaryName() string {
	if runtime.GOOS == "windows" {
		return "mockly.exe"
	}
	return "mockly"
}

func TestInstallDownloadsAndVerifiesTheBinary(t *testing.T) {
	installEnv(t)
	asset := currentAsset(t)
	const binary = "#!/bin/sh\necho fake mockly\n"
	srv, requested := releaseServer(t, map[string]string{
		"/mirror/v1.2.3/" + asset:          binary,
		"/mirror/v1.2.3/" + checksumsAsset: checksums(asset, binary),
	}, nil)
	binDir := filepath.Join(t.TempDir(), "bin")
	// The env var wins over InstallOptions.BaseURL; a trailing slash is fine.
	t.Setenv("MOCKLY_DOWNLOAD_BASE_URL", srv.URL+"/mirror/")

	got, err := Install(InstallOptions{Version: "v1.2.3", BaseURL: "http://127.0.0.1:1/unused", BinDir: binDir})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if want := filepath.Join(binDir, binaryName()); got != want {
		t.Errorf("Install() = %q, want %q", got, want)
	}
	data, err := os.ReadFile(got)
	if err != nil || string(data) != binary {
		t.Fatalf("installed binary = %q, %v; want the download", data, err)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(got); fi.Mode().Perm()&0o111 == 0 {
			t.Errorf("installed binary mode %v is not executable", fi.Mode())
		}
	}
	if entries, _ := os.ReadDir(binDir); len(entries) != 1 {
		t.Errorf("bin dir has %d entries, want only the binary (no leftover temporary file)", len(entries))
	}
	want := []string{"/mirror/v1.2.3/" + checksumsAsset, "/mirror/v1.2.3/" + asset}
	if r := requested(); strings.Join(r, " ") != strings.Join(want, " ") {
		t.Errorf("requested %v, want %v", r, want)
	}

	// Installed: a second Install downloads nothing.
	if _, err := Install(InstallOptions{Version: "v1.2.3", BinDir: binDir}); err != nil {
		t.Fatalf("second Install: %v", err)
	}
	if r := requested(); len(r) != 2 {
		t.Errorf("second Install downloaded again: %v", r)
	}
}

func TestInstallFailures(t *testing.T) {
	asset := currentAsset(t)
	const binary = "the real binary"
	for _, c := range []struct {
		name     string
		files    map[string]string
		handlers map[string]http.HandlerFunc
		wantErr  string
	}{
		{
			name:    "binary not found",
			files:   map[string]string{"/v1.2.3/" + checksumsAsset: checksums(asset, binary)},
			wantErr: "HTTP 404",
		},
		{
			name:    "checksums file not found",
			files:   map[string]string{"/v1.2.3/" + asset: binary},
			wantErr: checksumsAsset + " to verify the mockly binary: server returned HTTP 404",
		},
		{
			name: "asset not in the checksums file",
			files: map[string]string{
				"/v1.2.3/" + asset:          binary,
				"/v1.2.3/" + checksumsAsset: sha256Hex(binary) + "  mockly-plan9-amd64\n",
			},
			wantErr: "has no sha256 for " + asset,
		},
		{
			name: "checksum mismatch",
			files: map[string]string{
				"/v1.2.3/" + asset:          "a tampered binary",
				"/v1.2.3/" + checksumsAsset: checksums(asset, binary),
			},
			wantErr: "checksum mismatch",
		},
		{
			name:  "truncated download",
			files: map[string]string{"/v1.2.3/" + checksumsAsset: checksums(asset, binary)},
			handlers: map[string]http.HandlerFunc{"/v1.2.3/" + asset: func(w http.ResponseWriter, _ *http.Request) {
				// Promise the whole binary, send half: the server closes the
				// connection, the client sees an unexpected EOF.
				w.Header().Set("Content-Length", fmt.Sprint(len(binary)))
				_, _ = w.Write([]byte(binary[:len(binary)/2]))
			}},
			wantErr: "unexpected EOF",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			installEnv(t)
			srv, _ := releaseServer(t, c.files, c.handlers)
			binDir := t.TempDir()
			_, err := Install(InstallOptions{Version: "v1.2.3", BaseURL: srv.URL, BinDir: binDir})
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("Install() error = %v, want it to contain %q", err, c.wantErr)
			}
			if entries, _ := os.ReadDir(binDir); len(entries) != 0 {
				t.Errorf("a failed Install left %v in the bin dir", entries)
			}
		})
	}
}

func TestParseChecksum(t *testing.T) {
	sum := sha256Hex("x")
	listing := "# comment\n\n" + sha256Hex("y") + "  mockly-linux-amd64.deb\n" + strings.ToUpper(sum) + " *mockly-linux-amd64\r\n"
	if got, ok := parseChecksum(listing, "mockly-linux-amd64"); !ok || got != sum {
		t.Errorf("parseChecksum = %q, %v; want %q", got, ok, sum)
	}
	if _, ok := parseChecksum(listing, "mockly-linux"); ok {
		t.Error("parseChecksum matched a prefix of an asset name")
	}
	if _, ok := parseChecksum("abc  mockly-linux-amd64\n", "mockly-linux-amd64"); ok {
		t.Error("parseChecksum accepted a sum that is not 64 hex digits")
	}
}

func TestInstallRefusesAnHTTPBaseURLWithoutTheOptIn(t *testing.T) {
	installEnv(t)
	t.Setenv(allowInsecureEnv, "")
	srv, requested := releaseServer(t, map[string]string{}, nil)
	binDir := t.TempDir()
	_, err := Install(InstallOptions{Version: "v1.2.3", BaseURL: srv.URL, BinDir: binDir})
	if err == nil || !strings.Contains(err.Error(), "not https") || !strings.Contains(err.Error(), allowInsecureEnv+"=1") {
		t.Fatalf("Install() error = %v, want a \"not https\" error naming %s=1", err, allowInsecureEnv)
	}
	if r := requested(); len(r) != 0 {
		t.Errorf("requested %v over plain HTTP", r)
	}

	// Only exactly 1 opts in.
	t.Setenv(allowInsecureEnv, "true")
	if _, err := Install(InstallOptions{Version: "v1.2.3", BaseURL: srv.URL, BinDir: binDir}); err == nil || !strings.Contains(err.Error(), "not https") {
		t.Errorf("%s=true: Install() error = %v, want a \"not https\" error", allowInsecureEnv, err)
	}
}

func TestCheckRedirect(t *testing.T) {
	req := func(u string) *http.Request {
		r, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	from := []*http.Request{req("https://github.com/a")}
	if err := checkRedirect(req("https://objects.example.com/b"), from, false); err != nil {
		t.Errorf("https -> https refused: %v", err)
	}
	if err := checkRedirect(req("http://objects.example.com/b"), from, false); err == nil || !strings.Contains(err.Error(), allowInsecureEnv) {
		t.Errorf("https -> http = %v, want a refusal naming %s", err, allowInsecureEnv)
	}
	if err := checkRedirect(req("http://objects.example.com/b"), from, true); err != nil {
		t.Errorf("https -> http with the opt-in refused: %v", err)
	}
	// Every hop is checked, not only a downgrade.
	if err := checkRedirect(req("http://b/"), []*http.Request{req("http://a/")}, false); err == nil {
		t.Error("http -> http followed without the opt-in")
	}
	if err := checkRedirect(req("http://b/"), []*http.Request{req("http://a/")}, true); err != nil {
		t.Errorf("http -> http with the opt-in refused: %v", err)
	}
	many := make([]*http.Request, 10)
	for i := range many {
		many[i] = req("https://a/")
	}
	if err := checkRedirect(req("https://a/"), many, true); err == nil {
		t.Error("an 11th redirect was followed")
	}
}
