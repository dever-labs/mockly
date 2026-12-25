package pack

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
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

// Warning receives conditions that did not fail an operation but that
// somebody should hear about (for example, a file that was written but whose
// directory could not be fsynced). It prints to stderr by default; a server
// points it at its logger.
var Warning = func(msg string) { fmt.Fprintln(os.Stderr, "warning: "+msg) }

// Indirections for the steps of an atomic write, so tests can make one fail
// the way a bind mount or a read-only directory makes it fail.
var (
	osCreateTemp = os.CreateTemp
	osRename     = os.Rename
	syncDirFn    = syncDir
)

// WriteFileAtomic replaces the file at path with data so that readers — and a
// crash at any point — see either the old content or the new, never a
// truncated mix: the data is written to a temp file in the same directory,
// fsynced, and renamed into place. An existing file keeps its permissions and
// a new one gets 0644; use WriteFileAtomicPerm for anything that must not be
// world-readable.
//
// Details that matter to callers:
//
//   - A file that already holds exactly data is left alone (no write, no new
//     inode, no mtime change), so an up-to-date file in a read-only directory
//     is not an error.
//   - A symlink at path is written through, not replaced — including a
//     dangling one, whose target is created.
//   - Where the rename route is impossible but the file itself can be
//     written, the file is overwritten in place instead (truncate, write,
//     fsync). That gives up atomicity, which is the best there is in those
//     places, and is what a plain write did before this function existed.
//     It happens when, and only when, the file exists and
//     the temp file can't be created because the directory is not writable
//     (EACCES, EPERM) or is on a read-only filesystem (EROFS) — a writable
//     file in a directory that isn't; or
//     the rename fails with EBUSY (the file is a mount point: a single-file
//     bind mount such as `docker run -v ./mockly.lock:/app/mockly.lock`),
//     EXDEV (file and directory are on different filesystems) or EACCES /
//     EPERM (a sticky or otherwise restricted directory).
//     Every other failure — a full disk, an I/O error, a missing directory —
//     is returned as it is, and the existing file is not touched.
//   - Replacing by rename gives the name a new inode, so a file with other
//     hard links stops sharing content with them. That is deliberate: the
//     alternative is writing in place, which loses crash-safety for
//     everybody in order to serve a layout (hard-linked working files)
//     where copy-on-write is the behaviour the other links expect. Hard
//     links are never split needlessly, though: see the first point.
//   - Once the rename has happened the new content is in place. Failing to
//     fsync the directory afterwards only weakens durability across a power
//     loss, so it is reported through Warning rather than as an error.
func WriteFileAtomic(path string, data []byte) error {
	return replaceFile(path, data, 0o644, false)
}

// WriteFileAtomicPerm is WriteFileAtomic for a file that must end up with
// exactly the permissions perm, whether it is new or already exists (0600
// for a file holding credentials). The temp file is created 0600 and only
// ever widened to perm, so the content is never readable by more than perm
// allows.
func WriteFileAtomicPerm(path string, data []byte, perm os.FileMode) error {
	return replaceFile(path, data, perm.Perm(), true)
}

func replaceFile(path string, data []byte, perm os.FileMode, forcePerm bool) error {
	target, err := resolveWriteTarget(path)
	if err != nil {
		return err
	}
	fi, statErr := os.Stat(target)
	exists := statErr == nil
	if exists && fi.Mode().IsRegular() {
		if !forcePerm {
			perm = fi.Mode().Perm()
		}
		if fi.Mode().Perm() == perm && fi.Size() == int64(len(data)) {
			if have, err := os.ReadFile(target); err == nil && bytes.Equal(have, data) {
				return nil
			}
		}
	}

	if exists && !fi.Mode().IsRegular() && !fi.IsDir() {
		// A device or a pipe is written to, never replaced by a file.
		return writeInPlace(target, data, perm, false)
	}

	stage, err := writeViaRename(target, data, perm, forcePerm)
	if err == nil {
		return nil
	}
	if !exists || !inPlaceFallback(stage, err) {
		return err
	}
	if ierr := writeInPlace(target, data, perm, forcePerm); ierr != nil {
		return fmt.Errorf("%w (and overwriting the file in place failed too: %w)", err, ierr)
	}
	return nil
}

// resolveWriteTarget follows a symlink at path — however long the chain, and
// whether or not its final target exists yet — to the path that should
// actually be written.
func resolveWriteTarget(path string) (string, error) {
	for range 40 {
		// The directory part can be resolved by the OS; only the last
		// element may legitimately not exist.
		if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
			path = filepath.Join(dir, filepath.Base(path))
		}
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			// Not a symlink, or nothing there: write it (and let the write
			// report whatever is wrong with the path).
			return path, nil //nolint:nilerr // see above
		}
		link, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(path), link)
		}
		path = link
	}
	return "", &os.PathError{Op: "open", Path: path, Err: syscall.ELOOP}
}

// The steps of writeViaRename, for deciding whether a failure may fall back
// to an in-place write.
const (
	stageCreateTemp = iota
	stageWriteTemp
	stageRename
)

// writeViaRename is the atomic route: temp file beside target, fsync, rename.
// On failure it reports which step failed.
func writeViaRename(target string, data []byte, perm os.FileMode, forcePerm bool) (stage int, err error) {
	dir := filepath.Dir(target)
	tmp, err := osCreateTemp(dir, "."+filepath.Base(target)+tempMarker+"*")
	if err != nil {
		return stageCreateTemp, err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after a successful rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close() //nolint:errcheck,gosec // already failing
		return stageWriteTemp, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close() //nolint:errcheck,gosec // already failing
		return stageWriteTemp, err
	}
	if err := tmp.Close(); err != nil {
		return stageWriteTemp, err
	}
	// CreateTemp made it 0600. Some filesystems (FAT, some network mounts)
	// can't change modes at all; that only matters when the caller insists
	// on one.
	if err := os.Chmod(tmp.Name(), perm); err != nil && (forcePerm || !errors.Is(err, fs.ErrPermission)) {
		return stageWriteTemp, err
	}
	if err := osRename(tmp.Name(), target); err != nil {
		return stageRename, err
	}
	if err := syncDirFn(dir); err != nil {
		Warning(fmt.Sprintf("%s was written, but its directory could not be synced to disk (%v); the change may not survive a power loss", target, err))
	}
	return stageRename, nil
}

// inPlaceFallback reports whether a failure of the atomic route is one of
// the cases where the route itself is impossible (see WriteFileAtomic), as
// opposed to a genuine failure that an in-place write would only make worse.
func inPlaceFallback(stage int, err error) bool {
	switch stage {
	case stageCreateTemp:
		// The directory can't take a new file. fs.ErrPermission covers
		// EACCES and EPERM (and Windows' access-denied).
		return errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS)
	case stageRename:
		return errors.Is(err, syscall.EBUSY) || errors.Is(err, syscall.EXDEV) || errors.Is(err, fs.ErrPermission)
	default:
		return false
	}
}

// writeInPlace overwrites an existing file's content without replacing the
// file: not atomic, but it works on a mount point and in a directory that
// can't be written to.
func writeInPlace(target string, data []byte, perm os.FileMode, forcePerm bool) error {
	f, err := os.OpenFile(target, os.O_WRONLY, 0) //nolint:gosec // the caller's own file
	if err != nil {
		return err
	}
	fail := func(err error) error {
		f.Close() //nolint:errcheck,gosec // already failing
		return err
	}
	if forcePerm {
		// Before any of the new content is in it.
		if err := f.Chmod(perm); err != nil {
			return fail(err)
		}
	}
	if err := f.Truncate(0); err != nil {
		return fail(err)
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil && !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, syscall.EINVAL) {
		return fail(err)
	}
	return f.Close()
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

// syncFile fsyncs an existing file.
func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // callers pass their own files
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil && !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, syscall.EINVAL) {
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
		if !isTempName(e.Name()) {
			continue
		}
		fi, err := e.Info()
		if err != nil || time.Since(fi.ModTime()) < staleTempAge {
			continue
		}
		os.RemoveAll(filepath.Join(dir, e.Name())) //nolint:errcheck,gosec // best-effort
	}
}
