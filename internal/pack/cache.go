package pack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// The pack cache is content-addressed by tarball digest. One entry is
//
//	<cache>/packs/<sha256>/pack.tar.gz   the tarball, exactly as verified
//	<cache>/packs/<sha256>/content/...   its entries, extracted verbatim —
//	                                     the source files plus manifest.json,
//	                                     info.json and CHECKSUMS.sha256
//
// and is written under <cache>/locks/packs/<sha256>.lock. The tarball is
// kept because it is the only thing mockly.lock's integrity digest is a
// digest of: with it, an entry can be re-verified against the lock at any
// time (CachedPack.Verify), which is what --frozen-lockfile does. Without
// it (entries written by earlier builds held only the extracted files) an
// entry counts as not cached and is fetched again.
const (
	cacheContentDirName = "content"
)

// CachedPack is a verified, extracted pack: an entry of the content-addressed
// cache or, from a --frozen-lockfile install, a private snapshot of one (see
// Installer.Install).
type CachedPack struct {
	// Dir holds the pack's files at their original relative paths (the
	// entrypoint and everything it references), plus the bundled
	// manifest.json, info.json and CHECKSUMS.sha256.
	Dir string
	// Manifest is the copy bundled in the tarball (Tarball field nil).
	Manifest *Manifest

	integrity string // "sha256-<hex>" of the tarball this entry is keyed by
	tarball   string // where that tarball is, when it is not next to Dir
}

// EntrypointPath is the absolute path of the pack's mock definition file.
func (p *CachedPack) EntrypointPath() string {
	return filepath.Join(p.Dir, filepath.FromSlash(p.Manifest.Entrypoint))
}

// Integrity is the digest of the tarball this entry was extracted from, in
// mockly.lock form ("sha256-<hex>").
func (p *CachedPack) Integrity() string { return p.integrity }

// TarballPath is where the entry keeps its verified pack.tar.gz.
func (p *CachedPack) TarballPath() string {
	if p.tarball != "" {
		return p.tarball
	}
	return filepath.Join(filepath.Dir(p.Dir), TarballName)
}

// integrityHex extracts the hex digest from a "sha256-<hex>" integrity string,
// validating it so it is safe to use as a directory name.
func integrityHex(integrity string) (string, error) {
	h, ok := strings.CutPrefix(integrity, integrityPrefix)
	if !ok || len(h) != 64 || strings.Trim(h, "0123456789abcdef") != "" {
		return "", fmt.Errorf("pack: malformed integrity %q", truncateForError(integrity))
	}
	return h, nil
}

// LoadCached returns the cached pack for a tarball integrity, or (nil, nil) if
// it isn't cached. Contents were verified when stored and are trusted after
// that — the same model as Go's module cache; `mockly cache clean` resets it.
// For a check that does not extend that trust, see CachedPack.Verify.
//
// What is checked on every load, in every mode, because it decides which
// file gets served: the entry has its tarball (a regular file), its content
// directory is a real directory, with a readable manifest.json, and the
// entrypoint is a safe relative path to a regular file inside it (reached
// through real directories — nothing on the way, the content directory
// included, may be a symlink). An entry failing any of that counts as not
// cached: callers fetch the pack again and the entry is replaced.
func LoadCached(integrity string) (*CachedPack, error) {
	h, err := integrityHex(integrity)
	if err != nil {
		return nil, err
	}
	entry, err := PackCacheDir(h)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(filepath.Join(entry, TarballName)); err != nil || !fi.Mode().IsRegular() {
		return nil, nil //nolint:nilerr // no tarball: not a (current) cache entry
	}
	// The layout before the tarball was kept had the pack's files, and its
	// manifest.json, directly in the entry directory. Such an entry is not
	// one of ours even if the pack happened to ship files with our names.
	if _, err := os.Lstat(filepath.Join(entry, manifestFileName)); err == nil {
		return nil, nil
	}
	content := filepath.Join(entry, cacheContentDirName)
	if fi, err := os.Lstat(content); err != nil || !fi.IsDir() {
		return nil, nil //nolint:nilerr // no content directory of its own: not a cache entry
	}
	if fi, err := os.Lstat(filepath.Join(content, manifestFileName)); err != nil || !fi.Mode().IsRegular() {
		return nil, nil //nolint:nilerr // likewise
	}
	data, err := readCapped(filepath.Join(content, manifestFileName), maxManifestBytes)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, errFileTooLarge) {
		return nil, nil // (a manifest over its size cap is not one this cache extracted)
	}
	if err != nil {
		return nil, err
	}
	m, err := parseManifest(data)
	if err != nil {
		return nil, nil //nolint:nilerr // unreadable manifest: not cached
	}
	if m.Entrypoint != path.Clean(m.Entrypoint) || checkPackPath(m.Entrypoint) != nil || !regularFileInside(content, m.Entrypoint) {
		return nil, nil
	}
	return &CachedPack{Dir: content, Manifest: m, integrity: integrity}, nil
}

// regularFileInside reports whether the slash-separated relative path name
// is a regular file under root, reached through real directories only.
func regularFileInside(root, name string) bool {
	p := root
	segments := strings.Split(name, "/")
	for i, seg := range segments {
		p = filepath.Join(p, seg)
		fi, err := os.Lstat(p)
		if err != nil {
			return false
		}
		if last := i == len(segments)-1; (last && !fi.Mode().IsRegular()) || (!last && !fi.IsDir()) {
			return false
		}
	}
	return true
}

// Verify re-checks the entry against the digest it is keyed by — the digest
// mockly.lock pins — trusting nothing that sits in the cache directory:
//
//   - the kept pack.tar.gz must still have that sha256, and be a valid pack;
//   - the extracted tree must be exactly the tarball's content: every entry
//     present as a regular file with the same bytes (the bundled
//     manifest.json, info.json and CHECKSUMS.sha256 included), and nothing
//     else — no extra file or directory, no symlink, no device;
//   - no file in it may have another hard link: such a file can be changed
//     through its other name, from outside the cache, at any time after
//     this check (Unix; the link count is not looked at on Windows).
//
// Editing a cached file, or a file together with its CHECKSUMS.sha256 line,
// or the cached manifest's entrypoint, therefore fails: none of them can be
// made to agree with the tarball without changing the tarball's digest.
// On success p.Manifest is the manifest read from the tarball itself.
//
// The tarball is read as a stream and the files are hashed one at a time;
// memory use does not depend on the size of the pack.
func (p *CachedPack) Verify() error {
	_, err := p.verify()
	return err
}

func (p *CachedPack) verify() (*ArchiveInfo, error) {
	if _, err := integrityHex(p.integrity); err != nil {
		return nil, fmt.Errorf("pack: cached pack %s can't be verified: it was not loaded from the cache", p.Dir)
	}
	info, err := InspectArchiveFile(p.TarballPath())
	if err != nil {
		return nil, fmt.Errorf("cached %s: %w", TarballName, err)
	}
	if info.Integrity() != p.integrity {
		return nil, fmt.Errorf("cached %s: %w", TarballName, &IntegrityError{Want: p.integrity, Got: info.Integrity()})
	}

	want := make(map[string]string, len(info.Files)+len(metadataNames)) // name -> sha256 hex
	dirs := map[string]bool{".": true}
	for _, f := range info.Files {
		want[f.Name] = f.SHA256
	}
	for name, raw := range map[string][]byte{manifestFileName: info.ManifestRaw, infoFileName: info.InfoRaw, checksumsFileName: info.Checksums} {
		sum := sha256.Sum256(raw)
		want[name] = hex.EncodeToString(sum[:])
	}
	for name := range want {
		for d := path.Dir(name); !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
		}
	}

	if fi, err := os.Lstat(p.Dir); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("cached files: %s is not a directory", p.Dir)
	}
	seen := 0
	err = filepath.WalkDir(p.Dir, func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(p.Dir, file)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if d.IsDir() {
			if !dirs[name] {
				return fmt.Errorf("unexpected directory %q", name)
			}
			return nil
		}
		sum, known := want[name]
		switch {
		case !d.Type().IsRegular():
			return fmt.Errorf("%q is not a regular file", name)
		case !known:
			return fmt.Errorf("unexpected file %q", name)
		}
		if fi, err := d.Info(); err != nil {
			return err
		} else if links, ok := hardLinks(fi); ok && links > 1 {
			return fmt.Errorf("%q has %d hard links: it can be modified from outside the cache", name, links)
		}
		got, _, err := hashFile(file)
		if err != nil {
			return err
		}
		if got != sum {
			return fmt.Errorf("%q does not match the tarball", name)
		}
		seen++
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("cached files: %w", err)
	}
	if seen != len(want) {
		for name := range want {
			if !regularFileInside(p.Dir, name) {
				return nil, fmt.Errorf("cached files: %q is missing", name)
			}
		}
		return nil, errors.New("cached files: some are missing")
	}
	p.Manifest = info.Manifest
	return info, nil
}

// StoreCached is StoreCachedFile for a tarball held in memory. It exists for
// tests and small tools; installing a pack downloads it straight to disk.
func StoreCached(integrity string, tarball []byte) (*CachedPack, error) {
	return storeCached(context.Background(), integrity, func(dst string) (string, error) {
		sum := sha256.Sum256(tarball)
		return hex.EncodeToString(sum[:]), os.WriteFile(dst, tarball, 0o644) //nolint:gosec // cache files are not secret
	}, nil)
}

// StoreCachedFile verifies the tarball at tarballPath against integrity,
// validates it and extracts it into the cache, all as a stream: the file is
// copied into the cache's own filesystem while being hashed, and each entry
// is written out as it is read from there. Memory use is a small constant
// whatever the size of the pack. The file at tarballPath is left alone.
//
// The entry is assembled in a temporary sibling directory, fsynced, and
// renamed into place only once complete and verified — so a crash, or a
// checksum mismatch found at the very end of the archive, leaves nothing
// that LoadCached would trust.
//
// Writers of one digest are serialised by a lock file (flock / LockFileEx),
// across goroutines and across processes sharing the cache (parallel CI
// jobs). An entry already there is kept only if it passes Verify; one that
// does not — damaged, tampered with, or left by an older version — is moved
// aside and replaced by the freshly verified pack.
func StoreCachedFile(integrity, tarballPath string) (*CachedPack, error) {
	return storeCached(context.Background(), integrity, func(dst string) (string, error) {
		return copyFileHashed(tarballPath, dst)
	}, nil)
}

// copyFileHashed copies src to a new file dst as a stream and returns the
// sha256 (hex) of what it copied.
func copyFileHashed(src, dst string) (string, error) {
	in, err := os.Open(src) //nolint:gosec // the caller's file
	if err != nil {
		return "", err
	}
	defer in.Close()                                                       //nolint:errcheck // read-only
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // cache files are not secret
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		out.Close() //nolint:errcheck,gosec // already failing
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), out.Close()
}

// packLockPath is the lock file serialising writers of one cache entry.
func packLockPath(sha256hex string) (string, error) {
	root, err := LocksRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "packs", sha256hex+".lock"), nil
}

// storeCached puts the pack with the given integrity into the cache.
//
// obtain is called at most once, to write the tarball to the path it is
// given (inside the cache, so on its filesystem) and return the sha256 (hex)
// of what it wrote; it is not called at all if a valid entry already exists.
// check, if set, is run on the validated archive before the entry becomes
// visible (and on an existing entry before it is reused).
func storeCached(ctx context.Context, integrity string, obtain func(dst string) (string, error), check func(*ArchiveInfo) error) (*CachedPack, error) {
	h, err := integrityHex(integrity)
	if err != nil {
		return nil, err
	}
	entry, err := PackCacheDir(h)
	if err != nil {
		return nil, err
	}
	lockPath, err := packLockPath(h)
	if err != nil {
		return nil, err
	}
	parent := filepath.Dir(entry)
	for _, d := range []string{parent, filepath.Dir(lockPath)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	lock, err := AcquireFileLock(ctx, lockPath)
	if err != nil {
		return nil, fmt.Errorf("pack: locking the cache entry for %s: %w", integrity, err)
	}
	defer lock.Unlock() //nolint:errcheck // nothing to do about a failed unlock

	// Whoever held the lock before may have stored this very pack. An entry
	// is only reused if it verifies: this is the one place that has (or is
	// about to get) the real bytes to replace a bad one with.
	if cached, err := LoadCached(integrity); err != nil {
		return nil, err
	} else if cached != nil {
		if info, verr := cached.verify(); verr == nil {
			if check != nil {
				if err := check(info); err != nil {
					return nil, err
				}
			}
			return cached, nil
		}
	}

	removeStaleCacheTemps(parent, h)
	stage, err := os.MkdirTemp(parent, "."+h+tempMarker+"*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stage) //nolint:errcheck // gone after a successful rename

	tarball := filepath.Join(stage, TarballName)
	got, err := obtain(tarball)
	if err != nil {
		return nil, err
	}
	// Nothing parses the bytes before they are known to be the right ones.
	if FormatIntegrity(got) != integrity {
		return nil, &IntegrityError{Want: integrity, Got: FormatIntegrity(got)}
	}
	content := filepath.Join(stage, cacheContentDirName)
	info, err := extractArchiveFile(tarball, content)
	if err != nil {
		return nil, err
	}
	if info.Integrity() != integrity { // the file changed between the two reads
		return nil, &IntegrityError{Want: integrity, Got: info.Integrity()}
	}
	if check != nil {
		if err := check(info); err != nil {
			return nil, err
		}
	}
	if err := syncFile(tarball); err != nil {
		return nil, err
	}
	if err := syncDir(stage); err != nil {
		return nil, err
	}

	// Swap it in. Whatever occupies the destination did not verify; it is
	// moved aside under a unique name first, so that at no point is there a
	// half-deleted directory at the entry's path.
	if _, err := os.Lstat(entry); err == nil {
		aside := stage + ".old"
		if err := os.Rename(entry, aside); err != nil {
			return nil, fmt.Errorf("pack: replacing unusable cache entry %s: %w", entry, err)
		}
		defer os.RemoveAll(aside) //nolint:errcheck // best-effort; a leftover is a stale temp
	}
	if err := os.Rename(stage, entry); err != nil {
		return nil, fmt.Errorf("pack: moving pack into cache: %w", err)
	}
	if err := syncDir(parent); err != nil {
		return nil, err
	}
	return &CachedPack{Dir: filepath.Join(entry, cacheContentDirName), Manifest: info.Manifest, integrity: integrity}, nil
}

// removeStaleCacheTemps deletes the staging directories crashed stores left
// in the cache's packs directory (".<digest>.tmp-<random>", and the
// ".old" directories of replaced entries). The directory is shared by the
// stores of every digest, each under its own lock, so age alone says
// nothing: a download may legitimately take longer than any threshold. A
// leftover is removed only if nobody can be working in it — its digest's
// lock can be taken (ownHex is the digest whose lock the caller already
// holds) — and, as a second condition, it is older than staleTempAge.
// Best-effort: it never fails a store.
func removeStaleCacheTemps(dir, ownHex string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !isTempName(name) || len(name) < 1+64+len(tempMarker) || !strings.HasPrefix(name[65:], tempMarker) {
			continue // not a staging directory of this cache
		}
		h := name[1:65]
		if _, err := integrityHex(integrityPrefix + h); err != nil {
			continue
		}
		fi, err := e.Info()
		if err != nil || time.Since(fi.ModTime()) < staleTempAge {
			continue
		}
		if h != ownHex {
			lockPath, err := packLockPath(h)
			if err != nil {
				continue
			}
			lock, err := TryLockFile(lockPath)
			if err != nil {
				continue // somebody is storing that digest right now
			}
			os.RemoveAll(filepath.Join(dir, name)) //nolint:errcheck,gosec // best-effort
			lock.Unlock()                          //nolint:errcheck,gosec // nothing to do about a failed unlock
			continue
		}
		os.RemoveAll(filepath.Join(dir, name)) //nolint:errcheck,gosec // best-effort
	}
}

// extractArchiveFile validates the tarball at path as a stream (see
// InspectArchive) while writing every entry — metadata documents included,
// byte for byte — under dir, which it creates. Each file is fsynced, and
// every directory once its files are in place. dir must be somewhere that
// is discarded if this fails: entries are written before the archive as a
// whole is known to be valid.
func extractArchiveFile(path, dir string) (*ArchiveInfo, error) {
	return extractArchive(path, dir, true)
}

// extractArchive is extractArchiveFile with the fsyncs optional: a cache
// entry must survive a crash (durable); a snapshot that is thrown away
// afterwards need not.
func extractArchive(path, dir string, durable bool) (*ArchiveInfo, error) {
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, err
	}
	dirs := map[string]bool{dir: true}
	buf := make([]byte, 64<<10)
	info, err := inspectArchiveFile(path, defaultArchiveLimits, func(name string, _ int64, body io.Reader) error {
		// The walker already rejected unsafe names; re-checked right at the
		// write so extraction never depends on that staying in sync.
		if strings.Contains(name, "..") || filepath.IsAbs(name) {
			return fmt.Errorf("pack: unsafe file name %q in archive", name)
		}
		dst := filepath.Join(dir, filepath.FromSlash(name))
		// Every directory under dir is made here, so the ones that exist
		// are known: only the missing levels are created, one Mkdir each.
		// (os.MkdirAll would first Stat the directory, fail, and Stat its
		// parent — two more path syscalls per file, which Windows makes
		// costly: each converts a long path to an extended-length UTF-16
		// copy.)
		var missing []string
		for d := filepath.Dir(dst); !dirs[d]; d = filepath.Dir(d) {
			if d == filepath.Dir(d) {
				return fmt.Errorf("pack: %q is not inside %q", dst, dir)
			}
			missing = append(missing, d)
		}
		for i := len(missing) - 1; i >= 0; i-- {
			if err := os.Mkdir(missing[i], 0o755); err != nil {
				return err
			}
			dirs[missing[i]] = true
		}
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // cache files are not secret
		if err != nil {
			return err
		}
		// (The wrapper keeps io.CopyBuffer on the buffer it was given.)
		if _, err := io.CopyBuffer(struct{ io.Writer }{f}, body, buf); err != nil {
			f.Close() //nolint:errcheck,gosec // already failing
			return err
		}
		if durable {
			if err := f.Sync(); err != nil {
				f.Close() //nolint:errcheck,gosec // already failing
				return err
			}
		}
		return f.Close()
	})
	if err != nil {
		return nil, err
	}
	if durable {
		for d := range dirs {
			if err := syncDir(d); err != nil {
				return nil, err
			}
		}
	}
	return info, nil
}
