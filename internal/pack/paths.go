package pack

import (
	"fmt"
	"os"
	"path/filepath"
)

// cacheDirEnv overrides the base cache directory (useful for tests and for
// pinning the cache location in CI containers).
const cacheDirEnv = "MOCKLY_CACHE_DIR"

// TarballName is the fixed filename of a built pack artifact.
const TarballName = "pack.tar.gz"

// CacheRoot returns Mockly's base cache directory: $MOCKLY_CACHE_DIR if set,
// otherwise <os.UserCacheDir>/mockly.
func CacheRoot() (string, error) {
	if v := os.Getenv(cacheDirEnv); v != "" {
		return v, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("pack: locating user cache dir: %w", err)
	}
	return filepath.Join(base, "mockly"), nil
}

// tagOrLatest returns the reference tag, or "latest" when none was written,
// so build-store paths are always concrete.
func (r Reference) tagOrLatest() string {
	if r.Tag == "" {
		return LatestTag
	}
	return r.Tag
}

// BuildStorePath is where `mockly pack <dir> -t <ref>` writes by default — a
// local store keyed by the full reference, mirroring Docker's local image
// store. A bare `mockly publish <ref>` later looks the tarball up here.
func BuildStorePath(ref Reference) (string, error) {
	root, err := CacheRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "builds", ref.Host, ref.Namespace, ref.Name, ref.tagOrLatest(), TarballName), nil
}

// PackCacheDir is the shared content-addressed cache directory for a downloaded
// pack, keyed by its tarball sha256 (hex, no "sha256-" prefix).
func PackCacheDir(sha256hex string) (string, error) {
	root, err := CacheRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "packs", sha256hex), nil
}

// BuildsRoot and PacksRoot are the two top-level cache subtrees cleared by
// `mockly cache clean`.
func BuildsRoot() (string, error) {
	root, err := CacheRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "builds"), nil
}

func PacksRoot() (string, error) {
	root, err := CacheRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "packs"), nil
}
