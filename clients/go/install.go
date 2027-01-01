package mocklydriver

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const DefaultMocklyVersion = "v0.18.0" // x-release-please-version
const githubBase = "https://github.com/dever-labs/mockly/releases/download"

// GetBinaryPath returns the path to the Mockly binary, or empty string if not found.
// Checks: MOCKLY_BINARY_PATH env var, then binDir/mockly[.exe], then ./bin/mockly[.exe].
func GetBinaryPath(binDir string) string {
	if p := os.Getenv("MOCKLY_BINARY_PATH"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		return ""
	}

	name := "mockly"
	if runtime.GOOS == "windows" {
		name = "mockly.exe"
	}

	for _, dir := range []string{binDir, "./bin"} {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// Install downloads the Mockly binary for the current platform.
// Returns the path to the installed binary.
// Respects MOCKLY_BINARY_PATH, MOCKLY_NO_INSTALL, MOCKLY_DOWNLOAD_BASE_URL, MOCKLY_VERSION.
// HTTPS_PROXY / HTTP_PROXY are handled automatically by net/http.
func Install(opts InstallOptions) (string, error) {
	// 1. Check MOCKLY_BINARY_PATH first.
	if p := os.Getenv("MOCKLY_BINARY_PATH"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("MOCKLY_BINARY_PATH is set to %q but the file does not exist", p)
	}

	// 2. Resolve options from env.
	version := opts.Version
	if v := os.Getenv("MOCKLY_VERSION"); v != "" {
		version = v
	}
	if version == "" {
		version = DefaultMocklyVersion
	}

	baseURL := opts.BaseURL
	if u := os.Getenv("MOCKLY_DOWNLOAD_BASE_URL"); u != "" {
		baseURL = u
	}
	if baseURL == "" {
		baseURL = githubBase
	}
	baseURL = strings.TrimRight(baseURL, "/")

	binDir := opts.BinDir
	if binDir == "" {
		binDir = "./bin"
	}

	// 3. Check if already installed (skip if Force).
	if !opts.Force {
		if p := GetBinaryPath(binDir); p != "" {
			return p, nil
		}
	}

	// 4. Honour MOCKLY_NO_INSTALL.
	if os.Getenv("MOCKLY_NO_INSTALL") != "" {
		return "", fmt.Errorf(
			"MOCKLY_NO_INSTALL is set: refusing to download mockly binary; " +
				"set MOCKLY_BINARY_PATH to point at a pre-staged binary or unset MOCKLY_NO_INSTALL",
		)
	}

	// 5. Only https, unless opted out, before any request.
	insecure := os.Getenv(allowInsecureEnv) == "1" // exactly 1, as install.sh
	if err := requireSecure(baseURL, insecure); err != nil {
		return "", err
	}
	if !strings.HasPrefix(baseURL, "https://") {
		fmt.Fprintf(os.Stderr, "WARNING: downloading over an insecure connection (%s); the checksum does not protect against tampering.\n", baseURL)
	}
	client := downloadClient(insecure)

	// 6. Determine platform asset name.
	asset, err := getAssetName()
	if err != nil {
		return "", err
	}

	// 7. Build download URLs.
	downloadURL := fmt.Sprintf("%s/%s/%s", baseURL, version, asset)
	checksumsURL := fmt.Sprintf("%s/%s/%s", baseURL, version, checksumsAsset)

	// 8. Create destination directory.
	if err := os.MkdirAll(binDir, 0755); err != nil {
		return "", fmt.Errorf("creating bin directory %q: %w", binDir, err)
	}

	destName := "mockly"
	if runtime.GOOS == "windows" {
		destName = "mockly.exe"
	}
	dest := filepath.Join(binDir, destName)

	// 9. Read the release's checksum for the asset.
	want, err := fetchChecksum(client, checksumsURL, asset)
	if err != nil {
		return "", err
	}

	// 10. Download to a temporary file beside dest, hashing as it goes, so a
	// failed or corrupt download never leaves a binary at dest.
	tmp, err := os.CreateTemp(binDir, ".mockly-download-*")
	if err != nil {
		return "", fmt.Errorf("creating temporary file in %q: %w", binDir, err)
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // a no-op once renamed
	got, err := download(client, downloadURL, tmp)
	if cerr := tmp.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("closing %q: %w", tmp.Name(), cerr)
	}
	if err != nil {
		return "", err
	}
	if got != want {
		return "", fmt.Errorf("checksum mismatch for %s: %s lists sha256 %s, the download has %s", downloadURL, checksumsAsset, want, got)
	}

	// 11. Set executable bit on non-Windows, then move into place.
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tmp.Name(), 0755); err != nil {
			return "", fmt.Errorf("setting executable bit on %q: %w", tmp.Name(), err)
		}
	}
	if err := os.Rename(tmp.Name(), dest); err != nil {
		return "", fmt.Errorf("moving binary to %q: %w", dest, err)
	}

	return dest, nil
}

// allowInsecureEnv, set to 1, allows an http:// MOCKLY_DOWNLOAD_BASE_URL and
// a redirect from https to http. The checksums come from the same server as
// the binary, so over plain HTTP they catch a corrupted download, not a
// tampered one.
const allowInsecureEnv = "MOCKLY_ALLOW_INSECURE_DOWNLOAD"

// requireSecure refuses a URL that isn't https unless insecure: checksums.txt
// comes from the same origin as the binary, so over http it proves nothing.
func requireSecure(url string, insecure bool) error {
	if insecure || strings.HasPrefix(url, "https://") {
		return nil
	}
	return fmt.Errorf("refusing to download Mockly from %s: not https. Use an https mirror, or set %s=1 to allow it (checksums.txt then comes over the same insecure connection)", url, allowInsecureEnv)
}

// downloadClient follows up to 10 redirects, each of which must be https
// unless insecure.
func downloadClient(insecure bool) *http.Client {
	return &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return checkRedirect(req, via, insecure)
	}}
}

func checkRedirect(req *http.Request, via []*http.Request, insecure bool) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return requireSecure(req.URL.String(), insecure)
}

// checksumsAsset is the release asset listing every other asset's sha256
// (goreleaser's checksum.name_template in .goreleaser.yaml).
const checksumsAsset = "checksums.txt"

// fetchChecksum downloads the checksums file at url and returns the sha256
// it lists for asset. A mirror set with MOCKLY_DOWNLOAD_BASE_URL must serve
// it beside the binaries.
func fetchChecksum(client *http.Client, url, asset string) (string, error) {
	resp, err := client.Get(url) //nolint:noctx // URL is constructed from trusted inputs
	if err != nil {
		return "", fmt.Errorf("downloading %s: %w", url, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("downloading %s to verify the mockly binary: server returned HTTP %d", url, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("downloading %s: %w", url, err)
	}
	if sum, ok := parseChecksum(string(data), asset); ok {
		return sum, nil
	}
	return "", fmt.Errorf("%s has no sha256 for %s", url, asset)
}

// parseChecksum finds asset's sha256 in a sha256sum-style listing
// ("<hex>  <name>" per line; a "*" before the name marks binary mode).
func parseChecksum(listing, asset string) (string, bool) {
	for _, line := range strings.Split(listing, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != asset {
			continue
		}
		if sum, err := hex.DecodeString(fields[0]); err == nil && len(sum) == sha256.Size {
			return hex.EncodeToString(sum), true
		}
	}
	return "", false
}

// download writes the body at url to w and returns its sha256 in hex.
func download(client *http.Client, url string, w io.Writer) (string, error) {
	resp, err := client.Get(url) //nolint:noctx // URL is constructed from trusted inputs
	if err != nil {
		return "", fmt.Errorf("downloading mockly from %s: %w", url, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("downloading mockly: server returned HTTP %d for %s", resp.StatusCode, url)
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(w, h), resp.Body); err != nil {
		return "", fmt.Errorf("downloading mockly from %s: %w", url, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// getAssetName returns the platform-specific binary filename.
func getAssetName() (string, error) {
	return assetName(runtime.GOOS, runtime.GOARCH)
}

// assetName is the release asset holding the binary for goos/goarch
// (goreleaser's archive name_template "mockly-{{ .Os }}-{{ .Arch }}", with
// ".exe" on Windows; Windows on Arm gets the amd64 binary).
func assetName(goos, goarch string) (string, error) {
	switch goos {
	case "linux":
		switch goarch {
		case "amd64":
			return "mockly-linux-amd64", nil
		case "arm64":
			return "mockly-linux-arm64", nil
		}
	case "darwin":
		switch goarch {
		case "amd64":
			return "mockly-darwin-amd64", nil
		case "arm64":
			return "mockly-darwin-arm64", nil
		}
	case "windows":
		// No windows/arm64 build: Windows on Arm runs the amd64 one emulated.
		if goarch == "amd64" || goarch == "arm64" {
			return "mockly-windows-amd64.exe", nil
		}
	}
	return "", fmt.Errorf("unsupported platform: %s/%s", goos, goarch)
}
