package pack

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// CachedPack is a verified, extracted pack in the content-addressed cache
// (<cache>/packs/<sha256>/). The directory holds the pack's source files at
// their original relative paths, plus the bundled manifest.json, info.json
// and CHECKSUMS.sha256.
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
//
// For --frozen-lockfile, which does not extend that trust, see Verify.
//
// A cache directory without a readable manifest.json or without its
// CHECKSUMS.sha256 counts as not cached: callers fetch the pack again and
// StoreCached replaces the directory.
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
		return nil, nil
	}
	if _, err := os.Stat(filepath.Join(dir, checksumsFileName)); err != nil {
		return nil, nil
	}
	return &CachedPack{Dir: dir, Manifest: m}, nil
}

// Verify re-hashes the cached pack's files against the per-file checksums
// that came in its tarball (CHECKSUMS.sha256, kept in the cache directory):
// every source file must be listed and match, and nothing may have been
// added or removed. It catches a cache entry that was edited, truncated or
// otherwise damaged after it was stored.
//
// The tarball itself is not kept, so this is not a re-check of the lock's
// tarball digest: the checksums were verified against that digest when the
// pack was stored, and a change that rewrites both a file and its line in
// CHECKSUMS.sha256 is not detected. The cache's own manifest.json/info.json
// copies are not covered either.
func (p *CachedPack) Verify() error {
	checksums, err := os.ReadFile(filepath.Join(p.Dir, checksumsFileName))
	if err != nil {
		return fmt.Errorf("pack: reading cached checksums: %w", err)
	}
	files := map[string][]byte{}
	err = filepath.WalkDir(p.Dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(p.Dir, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		switch name {
		case manifestFileName, infoFileName, checksumsFileName:
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("pack: cached file %q is not a regular file", name)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[name] = data
		return nil
	})
	if err != nil {
		return err
	}
	return verifyChecksums(checksums, files)
}

// StoreCached verifies tarball against integrity, validates and extracts it,
// and moves it into the cache atomically: it is unpacked into a temporary
// sibling directory, fsynced, and renamed into place only once complete, so a
// crash never leaves a half-extracted pack that LoadCached would trust.
//
// A directory already at the destination that LoadCached does not accept
// (left by an older version or a damaged disk) is replaced.
func StoreCached(integrity string, tarball []byte) (*CachedPack, error) {
	return storeCached(integrity, tarball, nil)
}

// storeCached is StoreCached with an optional check run on the validated
// archive before anything is written to the cache.
func storeCached(integrity string, tarball []byte, check func(*Archive) error) (*CachedPack, error) {
	if err := VerifyIntegrity(tarball, integrity); err != nil {
		return nil, err
	}
	h, err := integrityHex(integrity)
	if err != nil {
		return nil, err
	}
	if check == nil {
		if cached, err := LoadCached(integrity); err != nil || cached != nil {
			return cached, err
		}
	}
	archive, err := ReadArchive(tarball)
	if err != nil {
		return nil, err
	}
	if check != nil {
		if err := check(archive); err != nil {
			return nil, err
		}
		if cached, err := LoadCached(integrity); err != nil || cached != nil {
			return cached, err
		}
	}

	dir, err := PackCacheDir(h)
	if err != nil {
		return nil, err
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}
	removeStaleTemps(parent)
	tmp, err := os.MkdirTemp(parent, "."+h+tempMarker+"*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp) //nolint:errcheck // gone after a successful rename

	// Every directory created under tmp, fsynced once its files are in place.
	dirs := map[string]bool{tmp: true}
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
		for d := filepath.Dir(dst); !dirs[d]; d = filepath.Dir(d) {
			dirs[d] = true
		}
		if err := writeFileSync(dst, data); err != nil {
			return nil, err
		}
	}
	infoJSON, err := marshalJSON(archive.Info)
	if err != nil {
		return nil, err
	}
	if err := writeFileSync(filepath.Join(tmp, infoFileName), infoJSON); err != nil {
		return nil, err
	}
	if err := writeFileSync(filepath.Join(tmp, checksumsFileName), archive.Checksums); err != nil {
		return nil, err
	}
	// manifest.json last: LoadCached keys "is it cached" off its presence.
	manifestJSON, err := marshalJSON(archive.Manifest)
	if err != nil {
		return nil, err
	}
	if err := writeFileSync(filepath.Join(tmp, manifestFileName), manifestJSON); err != nil {
		return nil, err
	}
	for d := range dirs {
		if err := syncDir(d); err != nil {
			return nil, err
		}
	}

	if err := os.Rename(tmp, dir); err != nil {
		// Another process may have stored the same content concurrently.
		if cached, lerr := LoadCached(integrity); lerr == nil && cached != nil {
			return cached, nil
		}
		// Otherwise whatever occupies the destination is not a usable cached
		// pack; it would block this digest forever, so replace it.
		if rerr := os.RemoveAll(dir); rerr != nil {
			return nil, fmt.Errorf("pack: replacing unusable cache entry %s: %w", dir, rerr)
		}
		if err := os.Rename(tmp, dir); err != nil {
			if cached, lerr := LoadCached(integrity); lerr == nil && cached != nil {
				return cached, nil
			}
			return nil, fmt.Errorf("pack: moving pack into cache: %w", err)
		}
	}
	if err := syncDir(parent); err != nil {
		return nil, err
	}
	return &CachedPack{Dir: dir, Manifest: archive.Manifest}, nil
}
