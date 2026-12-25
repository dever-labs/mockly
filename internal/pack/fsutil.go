package pack

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// tempMarker is part of every temporary file and directory name this package
// creates next to its final location (".<name>.tmp-<random>"). The leading
// dot keeps them out of the way of readers; the marker lets removeStaleTemps
// recognise leftovers.
const tempMarker = ".tmp-"

// staleTempAge is how old a leftover temp entry must be before it is treated
// as abandoned by a crashed process rather than in use by a live one.
const staleTempAge = time.Hour

// WriteFileAtomic replaces the file at path with data so that readers — and a
// crash at any point — see either the old content or the new, never a
// truncated mix: the data is written to a temp file in the same directory,
// fsynced, and renamed into place. An existing file keeps its permissions (a
// new one gets 0644), and a symlink at path is written through, not replaced.
func WriteFileAtomic(path string, data []byte) error {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	perm := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		perm = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+tempMarker+"*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after a successful rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close() //nolint:errcheck,gosec // already failing
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close() //nolint:errcheck,gosec // already failing
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), perm); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// writeFileSync creates (or truncates) path with data and fsyncs it. It is
// for files inside a directory that is itself renamed into place afterwards.
func writeFileSync(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close() //nolint:errcheck,gosec // already failing
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close() //nolint:errcheck,gosec // already failing
		return err
	}
	return f.Close()
}

// syncDir fsyncs a directory, making the creations and renames inside it
// durable. Platforms and filesystems that can't fsync a directory are not an
// error: there is nothing more to be done there.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EINVAL) {
		return nil
	}
	return err
}

// removeStaleTemps deletes temp entries in dir that a crashed process left
// behind (older than staleTempAge). Best-effort: it runs opportunistically
// before a write and never fails it.
func removeStaleTemps(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") || !strings.Contains(e.Name(), tempMarker) {
			continue
		}
		fi, err := e.Info()
		if err != nil || time.Since(fi.ModTime()) < staleTempAge {
			continue
		}
		os.RemoveAll(filepath.Join(dir, e.Name())) //nolint:errcheck,gosec // best-effort
	}
}
