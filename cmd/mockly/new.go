package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// scaffolder writes the files of `mockly new` and remembers what it created,
// so that a run that fails part-way can take exactly that back (see undo):
// a failed scaffold leaves the disk as it found it, not a half-made pack
// that the next run then refuses to touch.
type scaffolder struct {
	// force replaces what is already there instead of refusing to.
	force bool
	// created lists the files and directories that did not exist before, in
	// the order they were made.
	created []string
}

// mkdirAll is os.MkdirAll, recording every directory it had to make.
func (s *scaffolder) mkdirAll(dir string) error {
	var missing []string
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			break
		}
		missing = append(missing, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	err := os.MkdirAll(dir, 0o755)
	// Outermost first, also when MkdirAll got only part of the way.
	for i := len(missing) - 1; i >= 0; i-- {
		if _, statErr := os.Stat(missing[i]); statErr == nil {
			s.created = append(s.created, missing[i])
		}
	}
	return err
}

// write creates path with data. It never writes through a symlink (or into
// any other file that is already there):
//
//   - without force the file is created exclusively, which fails if anything
//     — a file, a directory, a symlink, even a dangling one — has the name;
//   - with force the data goes to a new file beside path that is then
//     renamed over it, which replaces a symlink itself, not what it points
//     to.
func (s *scaffolder) write(path string, data []byte) error {
	if !s.force {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) // #nosec G302 G304 -- a scaffolded source file, in the directory the user named
		if err != nil {
			return err
		}
		s.created = append(s.created, path)
		if _, err := f.Write(data); err != nil {
			f.Close() //nolint:errcheck,gosec // the write error is the one to report
			return err
		}
		return f.Close()
	}

	_, statErr := os.Lstat(path)
	existed := statErr == nil
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o644) // #nosec G302 -- a scaffolded source file, like the non-force path
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name()) //nolint:errcheck,gosec // best-effort cleanup; err is the one to report
		return err
	}
	if !existed {
		s.created = append(s.created, path)
	}
	return nil
}

// undo removes what this run created, newest first, and nothing else: a
// directory is only removed if it is empty again, and a file that --force
// replaced is not something this run created (its old content is gone and
// cannot be put back, which is what --force asked for).
func (s *scaffolder) undo() {
	for i := len(s.created) - 1; i >= 0; i-- {
		os.Remove(s.created[i]) //nolint:errcheck,gosec // best-effort: the command is already failing with the real error
	}
	s.created = nil
}

// lstatIfExists is os.Lstat with "does not exist" reported as (nil, nil).
func lstatIfExists(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("checking %q: %w", path, err)
	}
	return info, nil
}
