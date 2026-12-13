package pack

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CachedPack is a verified, extracted pack in the content-addressed cache
// (<cache>/packs/<sha256>/). The directory holds the pack's source files at
// their original relative paths, plus the bundled manifest.json/info.json.
type CachedPack struct {
	Dir      string
	Manifest *Manifest // the bundled copy (Tarball field nil)
}

// EntrypointPath is the absolute path of the pack's mock definition file.
func (p *CachedPack) EntrypointPath() string {
	return filepath.Join(p.Dir, filepath.FromSlash(p.Manifest.Entrypoint))
}

// integrityHex extracts the hex digest from a "sha256-<hex>" integrity string,
// validating it so it is safe to use as a directory name.
func integrityHex(integrity string) (string, error) {
	h, ok := strings.CutPrefix(integrity, integrityPrefix)
	if !ok || len(h) != 64 || strings.Trim(h, "0123456789abcdef") != "" {
		return "", fmt.Errorf("pack: malformed integrity %q", integrity)
	}
	return h, nil
}

// LoadCached returns the cached pack for a tarball integrity, or (nil, nil) if
// it isn't cached. Contents were verified when stored and are trusted after
// that — the same model as Go's module cache; `mockly cache clean` resets it.
func LoadCached(integrity string) (*CachedPack, error) {
	h, err := integrityHex(integrity)
	if err != nil {
		return nil, err
	}
	dir, err := PackCacheDir(h)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, manifestFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m, err := parseManifest(data)
	if err != nil {
		return nil, fmt.Errorf("pack: cached pack %s is corrupt (run `mockly cache clean`): %w", h, err)
	}
	return &CachedPack{Dir: dir, Manifest: m}, nil
}

// StoreCached verifies tarball against integrity, validates and extracts it,
// and moves it into the cache atomically: it is unpacked into a temporary
// sibling directory and renamed into place only once complete, so a crash
// never leaves a half-extracted pack that LoadCached would trust.
func StoreCached(integrity string, tarball []byte) (*CachedPack, error) {
	if err := VerifyIntegrity(tarball, integrity); err != nil {
		return nil, err
	}
	h, err := integrityHex(integrity)
	if err != nil {
		return nil, err
	}
	if cached, err := LoadCached(integrity); err != nil || cached != nil {
		return cached, err
	}
	archive, err := ReadArchive(tarball)
	if err != nil {
		return nil, err
	}

	dir, err := PackCacheDir(h)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), "."+h+".tmp-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp) //nolint:errcheck // gone after a successful rename

	for name, data := range archive.Files {
		// ReadArchive already rejected unsafe names; re-checked right at the
		// write so extraction never depends on that staying in sync.
		if strings.Contains(name, "..") || filepath.IsAbs(name) {
			return nil, fmt.Errorf("pack: unsafe file name %q in archive", name)
		}
		dst := filepath.Join(tmp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return nil, err
		}
	}
	infoJSON, err := marshalJSON(archive.Info)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(tmp, infoFileName), infoJSON, 0o644); err != nil {
		return nil, err
	}
	// manifest.json last: LoadCached keys "is it cached" off its presence.
	manifestJSON, err := marshalJSON(archive.Manifest)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(tmp, manifestFileName), manifestJSON, 0o644); err != nil {
		return nil, err
	}

	if err := os.Rename(tmp, dir); err != nil {
		// Another process may have stored the same content concurrently.
		if cached, lerr := LoadCached(integrity); lerr == nil && cached != nil {
			return cached, nil
		}
		return nil, fmt.Errorf("pack: moving pack into cache: %w", err)
	}
	return &CachedPack{Dir: dir, Manifest: archive.Manifest}, nil
}
