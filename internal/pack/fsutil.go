package pack

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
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

// Warning receives conditions that did not fail an operation but that
// somebody should hear about (for example, a file that was written but whose
// directory could not be fsynced). It prints to stderr by default; a server
// points it at its logger.
var Warning = func(msg string) { fmt.Fprintln(os.Stderr, "warning: "+msg) }

// Indirections for the steps of an atomic write, so tests can make one fail
// the way a bind mount, a read-only directory or a full disk makes it fail.
var (
	osCreateTemp      = os.CreateTemp   // the temp file of a write with known permissions (created 0600)
	osCreateTempUmask = createTempUmask // the temp file of a new file with default permissions
	osRename          = os.Rename
	syncDirFn         = syncDir
	osChown           = os.Chown
	fileOwner         = statOwner  // uid and gid of a file, where the platform has them
	currentUID        = os.Geteuid // -1 where the platform has no uids
	// inPlaceWrite writes data at the start of f.
	inPlaceWrite = func(f *os.File, data []byte) (int, error) { return f.WriteAt(data, 0) }
	// tempWrite writes data to the temp file of the atomic route.
	tempWrite = func(f *os.File, data []byte) (int, error) { return f.Write(data) }
)

// WriteFileAtomic replaces the file at path with data so that readers — and a
// crash at any point — see either the old content or the new, never a
// truncated mix: the data is written to a temp file in the same directory,
// fsynced, and renamed into place. An existing file keeps its permissions; a
// new one gets what os.WriteFile(path, data, 0666) would give it (0666 less
// the process umask, typically 0644). Use WriteFileAtomicPerm for anything
// that must not be world-readable.
//
// Details that matter to callers:
//
//   - A file that already holds exactly data is left alone (no write, no new
//     inode, no mtime change), so an up-to-date file in a read-only directory
//     is not an error.
//   - Only regular files are written. A path that is a directory, a device,
//     a pipe or a socket is an error, and nothing is attempted.
//   - A symlink at path is written through, not replaced — including a
//     dangling one, whose target is created. The exception is a symlink
//     that somebody else planted: one owned by another user, in a directory
//     that group or others can write to (a shared or sticky directory such
//     as /tmp), is refused, as the kernel itself does where
//     fs.protected_symlinks is on. (Unix only: Windows has no file owners
//     in this sense, and creating a symlink there is a privileged
//     operation.)
//   - Writers of one file take turns, across processes: each holds an
//     exclusive flock on the existing file while it writes, whichever route
//     it takes, and one that waited re-reads the situation before writing.
//     So two concurrent writers leave exactly one writer's content, never
//     an interleaving. (Unix; on Windows writers are serialised within one
//     process only. A filesystem without flock support — some network
//     mounts — is written without the lock.)
//   - Replacing by rename makes the file the writer's: the new inode belongs
//     to the calling user. Where that differs from the old file's owner or
//     group, the old ownership is restored if the caller is allowed to
//     (root rewriting a user's mockly.lock leaves it the user's); otherwise
//     the file changes hands, which is all an unprivileged writer can do.
//   - Where the rename route is impossible but the file itself can be
//     written, the file is overwritten in place instead. That gives up
//     atomicity, which is the best there is in those places, and is what a
//     plain write did before this function existed. It happens when, and
//     only when, the file exists and
//     the temp file can't be created because the directory is not writable
//     (EACCES, EPERM) or is on a read-only filesystem (EROFS) — a writable
//     file in a directory that isn't; or
//     the rename fails with EBUSY (the file is a mount point: a single-file
//     bind mount such as `docker run -v ./mockly.lock:/app/mockly.lock`),
//     EXDEV (file and directory are on different filesystems) or EACCES /
//     EPERM (a sticky or otherwise restricted directory).
//     Every other failure — a full disk, an I/O error, a missing directory —
//     is returned as it is, and the existing file is not touched.
//   - An in-place write does not truncate first: the new content is written
//     over the old from the start and the file is cut to length afterwards,
//     so a write that fails halfway (a full filesystem) has destroyed
//     nothing yet — the previous content, read beforehand, is written back
//     and the error says so. Only if that fails too is the file left
//     damaged, and the error says that instead.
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
	return replaceFile(path, data, 0, false)
}

// WriteFileAtomicPerm is WriteFileAtomic for a file that must end up with
// exactly the permissions perm, whether it is new or already exists (0600
// for a file holding credentials), whatever the umask. The temp file is
// created 0600 and only ever widened to perm, so the content is never
// readable by more than perm allows.
func WriteFileAtomicPerm(path string, data []byte, perm os.FileMode) error {
	return replaceFile(path, data, perm.Perm(), true)
}

func replaceFile(path string, data []byte, perm os.FileMode, forcePerm bool) error {
	target, err := resolveWriteTarget(path)
	if err != nil {
		return err
	}
	if err := checkWritable(target); err != nil {
		return err
	}
	// From here to the end, no other writer of this file is at work.
	unlock := lockWriteTarget(target)
	defer unlock()

	fi, statErr := os.Lstat(target)
	exists := statErr == nil
	if exists {
		if !fi.Mode().IsRegular() { // it changed while the lock was awaited
			return checkWritable(target)
		}
		if !forcePerm {
			perm = fi.Mode().Perm()
		}
		if fi.Mode().Perm() == perm && fi.Size() == int64(len(data)) {
			if have, err := os.ReadFile(target); err == nil && bytes.Equal(have, data) {
				return nil
			}
		}
	}

	w := atomicWrite{target: target, data: data, perm: perm, umaskPerm: !exists && !forcePerm, forcePerm: forcePerm}
	if exists {
		w.replaces = fi
	}
	stage, err := w.viaRename()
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

// checkWritable refuses a target that exists and is not a regular file.
// Writing "through" a device or a pipe is not something replacing a file's
// content can mean (a pipe would block for ever waiting for a reader), and
// replacing one by a regular file is not what the caller asked for either.
func checkWritable(target string) error {
	fi, err := os.Lstat(target)
	if err != nil || fi.Mode().IsRegular() {
		return nil //nolint:nilerr // nothing there (or not ours to judge): the write reports what is wrong
	}
	return &os.PathError{Op: "write", Path: target, Err: fmt.Errorf("it is %s, not a regular file; refusing to write to it", describeFileMode(fi.Mode()))}
}

// describeFileMode names what kind of non-regular file a mode is.
func describeFileMode(m os.FileMode) string {
	switch {
	case m.IsDir():
		return "a directory"
	case m&os.ModeSymlink != 0:
		return "a symbolic link"
	case m&os.ModeNamedPipe != 0:
		return "a named pipe"
	case m&os.ModeSocket != 0:
		return "a socket"
	case m&os.ModeDevice != 0:
		return "a device"
	}
	return "a special file"
}

// resolveWriteTarget follows a symlink at path — however long the chain, and
// whether or not its final target exists yet — to the path that should
// actually be written. A link planted by another user in a directory others
// can write to is refused (see WriteFileAtomic).
func resolveWriteTarget(path string) (string, error) {
	for range 40 {
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			// Not a symlink, or nothing there: write it (and let the write
			// report whatever is wrong with the path). The path is kept as
			// the caller spelled it — the OS follows links in its directory
			// part anyway — so errors and warnings name the file the way
			// the user knows it, not its real path (on Windows, not the long
			// form of an 8.3 name such as RUNNER~1; on macOS, not /private/var).
			return path, nil //nolint:nilerr // see above
		}
		if err := checkLinkOwner(path, fi); err != nil {
			return "", err
		}
		link, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(link) {
			// Relative to the directory the link is really in: ".." in it
			// climbs from there, not from the name of a linked directory.
			dir := filepath.Dir(path)
			if real, err := filepath.EvalSymlinks(dir); err == nil {
				dir = real
			}
			link = filepath.Join(dir, link)
		}
		path = link
	}
	return "", &os.PathError{Op: "open", Path: path, Err: syscall.ELOOP}
}

// checkLinkOwner refuses to follow the symlink at path (whose Lstat is fi)
// if it belongs to another user and sits in a directory that group or
// others can write to: there, anybody could have put it in the way to
// redirect this write to a file of their choosing.
func checkLinkOwner(path string, fi os.FileInfo) error {
	me := currentUID()
	owner, _, ok := fileOwner(fi)
	if !ok || me < 0 || owner == me {
		return nil
	}
	dir, err := os.Stat(filepath.Dir(path))
	if err != nil || dir.Mode().Perm()&0o022 == 0 {
		return nil //nolint:nilerr // only the directory's owner could have made the link
	}
	return &os.PathError{Op: "write", Path: path, Err: fmt.Errorf("refusing to write through a symbolic link owned by another user (uid %d) in a directory that others can write to", owner)}
}

// The steps of the rename route, for deciding whether a failure may fall
// back to an in-place write.
const (
	stageCreateTemp = iota
	stageWriteTemp
	stageRename
)

// atomicWrite is one write by the atomic route.
type atomicWrite struct {
	target    string
	data      []byte
	perm      os.FileMode
	forcePerm bool        // perm is required, not merely preserved
	umaskPerm bool        // a new file: let the OS apply the umask instead of perm
	replaces  os.FileInfo // the file being replaced, if there is one
}

// viaRename is the atomic route: temp file beside target, fsync, rename. On
// failure it reports which step failed.
func (w atomicWrite) viaRename() (stage int, err error) {
	dir := filepath.Dir(w.target)
	pattern := "." + filepath.Base(w.target) + tempMarker + "*"
	create := osCreateTemp
	if w.umaskPerm {
		create = osCreateTempUmask
	}
	tmp, err := create(dir, pattern)
	if err != nil {
		return stageCreateTemp, err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after a successful rename
	if _, err := tempWrite(tmp, w.data); err != nil {
		tmp.Close() //nolint:errcheck,gosec // already failing
		return stageWriteTemp, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close() //nolint:errcheck,gosec // already failing
		return stageWriteTemp, err
	}
	created, statErr := tmp.Stat()
	if err := tmp.Close(); err != nil {
		return stageWriteTemp, err
	}
	// The new inode is the caller's; give it back to whoever owned the file
	// it replaces, where the caller may. Best-effort by nature: only root
	// can give a file away, and a user only to a group they are in.
	if w.replaces != nil && statErr == nil {
		wantUID, wantGID, ok := fileOwner(w.replaces)
		haveUID, haveGID, _ := fileOwner(created)
		if ok && (wantUID != haveUID || wantGID != haveGID) {
			osChown(tmp.Name(), wantUID, wantGID) //nolint:errcheck,gosec // see above
		}
	}
	if !w.umaskPerm {
		// CreateTemp made it 0600 (and a chown clears set-id bits, which is
		// why this comes after). Some filesystems (FAT, some network
		// mounts) can't change modes at all; that only matters when the
		// caller insists on one.
		if err := os.Chmod(tmp.Name(), w.perm); err != nil && (w.forcePerm || !errors.Is(err, fs.ErrPermission)) {
			return stageWriteTemp, err
		}
	}
	if err := osRename(tmp.Name(), w.target); err != nil {
		return stageRename, err
	}
	if err := syncDirFn(dir); err != nil {
		Warning(fmt.Sprintf("%s was written, but its directory could not be synced to disk (%v); the change may not survive a power loss", w.target, err))
	}
	return stageRename, nil
}

// createTempUmask is os.CreateTemp for a file that should get the
// permissions a newly created file gets by default — 0666 less the umask,
// applied by the OS itself (reading the umask means changing it, for the
// whole process, for an instant).
func createTempUmask(dir, pattern string) (*os.File, error) {
	prefix, suffix, _ := strings.Cut(pattern, "*")
	for try := 0; ; try++ {
		name := filepath.Join(dir, prefix+strconv.FormatUint(uint64(rand.Uint32()), 10)+suffix)
		f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666) //nolint:gosec // the umask decides, as for any new file
		if errors.Is(err, fs.ErrExist) && try < 10000 {
			continue
		}
		return f, err
	}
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

// writeInPlace overwrites an existing regular file's content without
// replacing the file: not atomic, but it works on a mount point and in a
// directory that can't be written to. The caller holds the file's write
// lock. See WriteFileAtomic for what a failed write leaves behind.
func writeInPlace(target string, data []byte, perm os.FileMode, forcePerm bool) error {
	f, err := os.OpenFile(target, os.O_RDWR, 0) //nolint:gosec // the caller's own file
	readable := err == nil
	if err != nil {
		// Writable but not readable: it can still be written, only not
		// saved first.
		if f, err = os.OpenFile(target, os.O_WRONLY, 0); err != nil { //nolint:gosec // the caller's own file
			return err
		}
	}
	fail := func(err error) error {
		f.Close() //nolint:errcheck,gosec // already failing
		return err
	}
	if fi, err := f.Stat(); err != nil {
		return fail(err)
	} else if !fi.Mode().IsRegular() {
		return fail(&os.PathError{Op: "write", Path: target, Err: fmt.Errorf("it is %s, not a regular file; refusing to write to it", describeFileMode(fi.Mode()))})
	}
	var original []byte
	if readable {
		if original, err = io.ReadAll(f); err != nil {
			readable = false
		}
	}
	// restore puts the previous content back after a failed write and words
	// the outcome.
	restore := func(cause error) error {
		if !readable {
			return fmt.Errorf("writing %s in place failed (%w) and its previous content could not be read beforehand to put it back: the file may be damaged — restore it from version control or a backup", target, cause)
		}
		_, werr := f.WriteAt(original, 0)
		if werr == nil {
			werr = f.Truncate(int64(len(original)))
		}
		if werr != nil {
			return fmt.Errorf("writing %s in place failed (%w) and putting its previous content back failed too (%v): the file is damaged — restore it from version control or a backup", target, cause, werr)
		}
		f.Sync() //nolint:errcheck,gosec // best-effort: it is the content that was there before
		return fmt.Errorf("writing %s in place failed (%w); its previous content was put back, nothing was changed", target, cause)
	}
	if forcePerm {
		// Before any of the new content is in it.
		if err := f.Chmod(perm); err != nil {
			return fail(err)
		}
	}
	// Not truncated first: until the new content is in full, every byte of
	// the old one that has not been overwritten is still there.
	if n, err := inPlaceWrite(f, data); err != nil || n != len(data) {
		if err == nil {
			err = io.ErrShortWrite
		}
		return fail(restore(err))
	}
	if err := f.Truncate(int64(len(data))); err != nil {
		return fail(restore(err))
	}
	if err := f.Sync(); err != nil && !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, syscall.EINVAL) {
		return fail(err)
	}
	return f.Close()
}

// errFileTooLarge is matched by readCapped's error for a file over its limit.
var errFileTooLarge = errors.New("file is larger than it may be")

// readCapped reads the file at path, which may hold at most limit bytes: a
// longer one is an error matching errFileTooLarge, and no more than limit+1
// bytes of it are ever read. It is for the small documents this package
// keeps on disk — a manifest, an index — each of which has a size cap that
// the copy in memory must not be allowed to exceed just because the file
// (in a cache or a storage directory somebody else can write to) does.
func readCapped(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // callers pass their own files
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s: %w (over %d bytes)", path, errFileTooLarge, limit)
	}
	return data, nil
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
