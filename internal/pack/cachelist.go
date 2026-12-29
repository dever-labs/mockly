package pack

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/Masterminds/semver/v3"
)

// CacheEntry is one downloaded pack in the cache (see LoadCached).
type CacheEntry struct {
	Integrity string // "sha256-<hex>" of its tarball: the key it is stored under
	Dir       string // the entry's directory, <cache>/packs/<hex>
	Size      int64  // bytes on disk: the tarball plus the extracted files
	// Pack is the entry as LoadCached reads it, or nil when LoadCached does
	// not accept it (a damaged entry, or one an earlier version wrote): it
	// counts as not cached and is downloaded again when needed.
	Pack *CachedPack
}

// Name and Tag are the pack and version the entry holds, from its bundled
// manifest; empty for an entry LoadCached does not accept.
func (e CacheEntry) Name() string {
	if e.Pack == nil {
		return ""
	}
	return e.Pack.Manifest.Name
}

func (e CacheEntry) Tag() string {
	if e.Pack == nil {
		return ""
	}
	return e.Pack.Manifest.Tag
}

// ListCached returns every entry of the download cache, sorted by pack name,
// then newest version first. Staging directories of stores in progress are
// not entries and are not listed. A missing cache is empty.
func ListCached() ([]CacheEntry, error) {
	root, err := PacksRoot()
	if err != nil {
		return nil, err
	}
	dirents, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pack: reading the cache: %w", err)
	}
	var out []CacheEntry
	for _, d := range dirents {
		integrity := integrityPrefix + d.Name()
		if !d.IsDir() || func() bool { _, err := integrityHex(integrity); return err != nil }() {
			continue // a staging directory, or not ours
		}
		p, err := LoadCached(integrity)
		if err != nil {
			return nil, err
		}
		dir := filepath.Join(root, d.Name())
		out = append(out, CacheEntry{Integrity: integrity, Dir: dir, Size: diskUsage(dir), Pack: p})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Name() != b.Name() {
			return a.Name() < b.Name()
		}
		va, errA := semver.NewVersion(a.Tag())
		vb, errB := semver.NewVersion(b.Tag())
		if errA == nil && errB == nil && !va.Equal(vb) {
			return va.GreaterThan(vb)
		}
		return a.Integrity < b.Integrity
	})
	return out, nil
}

// diskUsage is the total size of the regular files under dir (symlinks are
// not followed).
func diskUsage(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // best-effort: a size, not a check
		}
		if d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// RemoveCached removes the cache entry of a tarball digest, holding the
// entry's lock so it doesn't pull an entry out from under a store of the same
// digest. Removing an entry that isn't there is not an error. The pack is
// downloaded again, and verified against mockly.lock, the next time it is
// needed.
func RemoveCached(ctx context.Context, integrity string) error {
	h, err := integrityHex(integrity)
	if err != nil {
		return err
	}
	entry, err := PackCacheDir(h)
	if err != nil {
		return err
	}
	lockPath, err := packLockPath(h)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return err
	}
	lock, err := AcquireFileLock(ctx, lockPath)
	if err != nil {
		return fmt.Errorf("pack: locking the cache entry for %s: %w", integrity, err)
	}
	defer lock.Unlock() //nolint:errcheck // nothing to do about a failed unlock
	if err := os.RemoveAll(entry); err != nil {
		return fmt.Errorf("pack: removing %s: %w", entry, err)
	}
	return nil
}

// BuildEntry is one tarball in the local build store (see BuildStorePath).
type BuildEntry struct {
	Ref  Reference // host/namespace/name:tag it was built as
	Path string
}

// ListBuilds returns the build store's tarballs for ref's host, namespace and
// name whose tag ref matches (every tag when ref has none).
func ListBuilds(ref Reference) ([]BuildEntry, error) {
	root, err := BuildsRoot()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(root, ref.Host, ref.Namespace, ref.Name)
	if _, err := os.Lstat(dir); err != nil {
		// Not there — or a name that can't exist here, such as a host with
		// a port on Windows, where a path can't hold ':'.
		return nil, nil //nolint:nilerr // nothing was built under it
	}
	dirents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []BuildEntry
	for _, d := range dirents {
		if !d.IsDir() {
			continue
		}
		tag := d.Name()
		if tag != LatestTag && !ref.Matches(tag) {
			continue
		}
		if tag == LatestTag && !ref.IsLatest() {
			continue
		}
		path := filepath.Join(dir, tag, TarballName)
		if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		b := ref
		b.Tag, b.MockID = tag, ""
		out = append(out, BuildEntry{Ref: b, Path: path})
	}
	return out, nil
}
