package pack

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ReconcileReport is what Reconcile found, and did, for one pack.
type ReconcileReport struct {
	// Pack is "namespace/name".
	Pack string
	// IndexProblem says why the stored index.json could not be used as it
	// was ("" if it could): missing while versions exist, empty,
	// unparseable, naming another pack, or holding invalid entries.
	IndexProblem string
	// Added are the tags of complete version directories the index did not
	// list (a crash between storing a version and rewriting the index, or a
	// lost index) and now does.
	Added []string
	// Missing are the tags the index lists whose version directory is gone
	// or lacks a file. They stay listed: the entry is the only record of the
	// digest that tag was published with, and dropping it would let other
	// content be published under an immutable tag. Publishing (or importing)
	// the same bytes again restores the files; until then the version
	// resolves but can't be downloaded, which an operator needs to know.
	Missing []string
	// Corrected are the tags whose index entry stated another tarball digest
	// than the pack.tar.gz in their directory has, where that tarball is
	// exactly the one (size and digest) the directory's manifest.json names.
	// The directory vouches for itself, so the index was changed to match it.
	Corrected []string
	// Damaged are the tags whose directory holds a pack.tar.gz that is not
	// the one its own manifest.json names (another size or digest), or whose
	// manifest.json is unusable or names another pack or tag. Nothing on
	// disk vouches for those bytes, so the index keeps the digest the tag
	// was published with, and a registry refuses to serve the tarball until
	// an operator restores it.
	Damaged []string
	// Incomplete are directories under the pack that are neither listed nor
	// a complete version (leftovers of an interrupted write, or a tarball
	// that is not the one its manifest.json names). They are left alone; a
	// publish of that tag completes or replaces them.
	Incomplete []string
	// Rewritten reports that index.json was written.
	Rewritten bool
}

// Notable reports whether there is anything in the report worth logging.
func (r *ReconcileReport) Notable() bool {
	return r.IndexProblem != "" || len(r.Added) > 0 || len(r.Missing) > 0 || len(r.Corrected) > 0 || len(r.Damaged) > 0 || len(r.Incomplete) > 0 || r.Rewritten
}

// String renders the report on one line, for a log.
func (r *ReconcileReport) String() string {
	var parts []string
	if r.IndexProblem != "" {
		parts = append(parts, IndexFileName+" was "+r.IndexProblem)
	}
	if len(r.Added) > 0 {
		parts = append(parts, "indexed "+strings.Join(r.Added, ", "))
	}
	if len(r.Missing) > 0 {
		parts = append(parts, "listed but missing on disk: "+strings.Join(r.Missing, ", "))
	}
	if len(r.Corrected) > 0 {
		parts = append(parts, "corrected the digest listed for "+strings.Join(r.Corrected, ", "))
	}
	if len(r.Damaged) > 0 {
		parts = append(parts, "damaged (tarball does not match its manifest.json): "+strings.Join(r.Damaged, ", "))
	}
	if len(r.Incomplete) > 0 {
		parts = append(parts, "incomplete directories left alone: "+strings.Join(r.Incomplete, ", "))
	}
	if len(parts) == 0 {
		return r.Pack + ": consistent"
	}
	return r.Pack + ": " + strings.Join(parts, "; ")
}

// Reconcile makes one pack's index.json agree with its version directories,
// which are what makes a version published:
//
//   - an index.json that is missing, empty, truncated or otherwise
//     unparseable is rebuilt instead of failing every publish to the pack
//     (and being served as it is) forever;
//   - every complete version directory — manifest.json naming this pack and
//     tag with a tarball digest, info.json, and a pack.tar.gz with exactly
//     that size and digest — that the index doesn't list is added, with the
//     tarball's modification time as its publish time;
//   - an index entry stating another digest than its directory's tarball has
//     is corrected to the tarball's (reported as Corrected) when that tarball
//     is the one its manifest.json names; when it is not, the entry is kept
//     and the version reported as Damaged. Every listed version's tarball is
//     hashed, which makes a reconcile proportional to what the pack stores —
//     it runs at startup and on repair, not per request;
//   - ordering and "latest" are recomputed.
//
// It never drops the entry of a version whose directory is complete, and it
// keeps (and reports, as Missing) entries whose directory is not there — see
// ReconcileReport. An index written by a newer schema version is an error
// and is not touched.
//
// PublishFile and ImportFile do this for the pack they write to. A registry
// server also calls ReconcileAll at startup, while it holds its storage lock,
// so reads are repaired too and not only the next publish.
func (l Layout) Reconcile(namespace, name string) (*ReconcileReport, error) {
	if !segmentRe.MatchString(namespace) || !segmentRe.MatchString(name) {
		return nil, fmt.Errorf("pack: invalid pack name %q", truncateForError(namespace+"/"+name))
	}
	dir := l.packDir(namespace, name)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return &ReconcileReport{Pack: namespace + "/" + name}, nil // nothing was ever published here
	}
	unlock, err := lockPack(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	_, report, err := l.reconcileLocked(dir, namespace+"/"+name, false)
	return report, err
}

// ReconcileAll runs Reconcile for every pack directory in the layout and
// returns the reports that have something to say (see Notable), sorted by
// pack. A pack that can't be reconciled doesn't stop the others; the errors
// are returned joined.
func (l Layout) ReconcileAll() ([]ReconcileReport, error) {
	// Directory listings, not a glob: Root is a path, and a glob would take
	// "[", "*" or "\\" in it for pattern syntax (and silently find nothing).
	packsDir := filepath.Join(l.Root, "v1", "packs")
	namespaces, err := os.ReadDir(packsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var reports []ReconcileReport
	var errs []error
	for _, ns := range namespaces { // os.ReadDir sorts by name
		if !ns.IsDir() || !segmentRe.MatchString(ns.Name()) {
			continue // not a namespace directory
		}
		names, err := os.ReadDir(filepath.Join(packsDir, ns.Name()))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", ns.Name(), err))
			continue
		}
		for _, name := range names {
			if !name.IsDir() || !segmentRe.MatchString(name.Name()) {
				continue // not a pack directory
			}
			report, err := l.Reconcile(ns.Name(), name.Name())
			if err != nil {
				errs = append(errs, fmt.Errorf("%s/%s: %w", ns.Name(), name.Name(), err))
				continue
			}
			if report.Notable() {
				reports = append(reports, *report)
			}
		}
	}
	return reports, errors.Join(errs...)
}

// reconcileLocked is Reconcile with the pack lock held; it returns the
// reconciled index. With quick set it only looks further than index.json
// and the directory listing when those two disagree, which is what makes it
// cheap enough to run on every publish (and means Missing is not computed).
func (l Layout) reconcileLocked(dir, repo string, quick bool) (*Index, *ReconcileReport, error) {
	report := &ReconcileReport{Pack: repo}
	indexPath := filepath.Join(dir, IndexFileName)
	raw, err := readCapped(indexPath, maxIndexBytes)
	if errors.Is(err, errFileTooLarge) {
		// Not damage to repair: rebuilding it from the version directories
		// would give the same oversized list.
		return nil, nil, fmt.Errorf("pack: %s: %w: it is over the %d-byte limit clients accept (the pack has too many versions)", indexPath, errIndexFull, maxIndexBytes)
	}
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	ix := &Index{SchemaVersion: SchemaVersion, Name: repo}
	if exists {
		parsed, problem, err := parseStoredIndex(raw, repo)
		if err != nil {
			return nil, nil, fmt.Errorf("pack: %s: %w", indexPath, err)
		}
		ix, report.IndexProblem = parsed, problem
	}

	// The yank and removal record (see yank.go) is the authority on those
	// flags, and the only record left of a removed version.
	st, err := readState(l.statePath(filepath.Base(filepath.Dir(dir)), filepath.Base(dir)))
	if err != nil {
		return nil, nil, err
	}
	stateChanged := applyState(ix, st)

	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	var unlisted []string
	leftovers := false
	for _, e := range entries {
		// Dot-prefixed entries are this package's temp files and directories.
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if v := ix.Find(e.Name()); v != nil && v.Removed {
			leftovers = true // the files of a removed version: deleted below
		} else if v == nil {
			unlisted = append(unlisted, e.Name())
		}
	}
	if !exists && len(unlisted) > 0 {
		report.IndexProblem = "missing"
	}
	if quick && report.IndexProblem == "" && len(unlisted) == 0 && !stateChanged && !leftovers {
		return ix, report, nil
	}

	for i := range ix.Versions {
		v := &ix.Versions[i]
		verDir := filepath.Join(dir, v.Tag)
		if v.Removed {
			// A tombstone: its files are meant to be gone, and are made so.
			if err := removeVersionFiles(dir, v.Tag); err != nil {
				return nil, nil, err
			}
			continue
		}
		if !versionServable(verDir) {
			report.Missing = append(report.Missing, v.Tag)
			continue
		}
		// The directory only overrides the index when it vouches for
		// itself: a tarball that is not the one its own manifest.json
		// names was changed (or cut short) behind the registry's back, and
		// the index's digest is the only record left of what was published.
		stored, ok := completeVersion(verDir, repo, v.Tag)
		switch {
		case !ok:
			report.Damaged = append(report.Damaged, v.Tag)
		case stored.SHA256 != v.SHA256:
			v.SHA256 = stored.SHA256
			report.Corrected = append(report.Corrected, v.Tag)
		}
	}
	for _, tag := range unlisted {
		v, ok := completeVersion(filepath.Join(dir, tag), repo, tag)
		if !ok {
			report.Incomplete = append(report.Incomplete, tag)
			continue
		}
		ix.Versions = append(ix.Versions, v)
		report.Added = append(report.Added, tag)
	}
	if len(report.Added) > 0 {
		applyState(ix, st) // a re-indexed version may be a yanked one
	}
	if err := ix.normalize(); err != nil {
		return nil, nil, err
	}
	if !exists && len(ix.Versions) == 0 {
		return ix, report, nil // nothing was ever published here
	}
	indexJSON, err := marshalJSON(ix)
	if err != nil {
		return nil, nil, err
	}
	if bytes.Equal(indexJSON, raw) {
		return ix, report, nil
	}
	// (The count bounds the size too: see indexWith.)
	if len(ix.Versions) > maxIndexVersions {
		return nil, nil, fmt.Errorf("pack: the reconciled %s for %s would list %d versions, over the limit of %d clients accept", IndexFileName, repo, len(ix.Versions), maxIndexVersions)
	}
	if err := WriteFileAtomic(indexPath, indexJSON); err != nil {
		return nil, nil, err
	}
	report.Rewritten = true
	return ix, report, nil
}

// errIndexFull is matched by the error for a stored index.json that already
// lists more versions than a client reads.
var errIndexFull = errors.New("index is full")

// parseStoredIndex reads a registry's own index.json for repo. What can be
// repaired comes back as a (possibly empty) index plus a description of the
// problem; the one thing that can't — an index from a newer schema, which
// must not be overwritten by a binary that doesn't understand it — is an
// error.
func parseStoredIndex(raw []byte, repo string) (ix *Index, problem string, err error) {
	empty := &Index{SchemaVersion: SchemaVersion, Name: repo}
	if len(bytes.TrimSpace(raw)) == 0 {
		return empty, "empty", nil
	}
	decoded, err := decodeIndex(raw)
	if errors.Is(err, errTooManyEntries) {
		// Not damage: rebuilding it from the version directories would give
		// the same list, and dropping any of it would unpublish versions.
		return nil, "", fmt.Errorf("%w: it lists more than %d versions (the pack has too many versions)", errIndexFull, maxIndexVersions)
	}
	if err != nil {
		return empty, fmt.Sprintf("unparseable (%v)", err), nil
	}
	parsed := *decoded
	switch {
	case parsed.SchemaVersion > SchemaVersion:
		return nil, "", fmt.Errorf("schema_version %d is newer than this mockly understands (%d); not touching it", parsed.SchemaVersion, SchemaVersion)
	case parsed.SchemaVersion != SchemaVersion:
		return empty, fmt.Sprintf("of unsupported schema_version %d", parsed.SchemaVersion), nil
	case parsed.Name != repo:
		return empty, fmt.Sprintf("the index of %q", truncateForError(parsed.Name)), nil
	}
	seen := map[string]bool{}
	valid := parsed.Versions[:0]
	for _, v := range parsed.Versions {
		if !isSemver(v.Tag) || seen[v.Tag] {
			problem = "listing invalid or duplicate tags"
			continue
		}
		seen[v.Tag] = true
		valid = append(valid, v)
	}
	parsed.Versions = valid
	return &parsed, problem, nil
}

// versionServable reports whether a version directory has the three files a
// registry serves for it.
func versionServable(verDir string) bool {
	for _, name := range []string{TarballName, manifestFileName, infoFileName} {
		if fi, err := os.Stat(filepath.Join(verDir, name)); err != nil || !fi.Mode().IsRegular() {
			return false
		}
	}
	return true
}

// completeVersion reports whether verDir is a complete stored version of
// repo:tag, and if so its index entry: the three served files, a
// manifest.json for this pack and tag, and a pack.tar.gz with the size and
// the digest that manifest states. The tarball is hashed — an entry is
// about to vouch for it.
func completeVersion(verDir, repo, tag string) (IndexVersion, bool) {
	if !isSemver(tag) || !versionServable(verDir) {
		return IndexVersion{}, false
	}
	raw, err := readCapped(filepath.Join(verDir, manifestFileName), maxManifestBytes)
	if err != nil {
		return IndexVersion{}, false
	}
	m, err := parseManifest(raw)
	if err != nil || m.Name != repo || m.Tag != tag || m.Tarball == nil {
		return IndexVersion{}, false
	}
	fi, err := os.Stat(filepath.Join(verDir, TarballName))
	if err != nil || fi.Size() != m.Tarball.SizeBytes {
		return IndexVersion{}, false
	}
	if have, _, err := hashFile(filepath.Join(verDir, TarballName)); err != nil || have != m.Tarball.SHA256 {
		return IndexVersion{}, false
	}
	return IndexVersion{Tag: tag, PublishedAt: fi.ModTime().UTC(), SHA256: m.Tarball.SHA256}, true
}

// isTempName reports whether name is one of this package's temporary files
// or directories (".<name>.tmp-<random>").
func isTempName(name string) bool {
	return strings.HasPrefix(name, ".") && strings.Contains(name, tempMarker)
}

// RemoveTempFiles deletes every temporary file and directory this package
// left anywhere under root — the ".<name>.tmp-<random>" entries of
// interrupted atomic writes, version stores and cache extractions — whatever
// their age, and returns how many it removed. Nothing else is touched, and
// symlinks are not followed.
//
// Unlike the opportunistic clean-up that runs before a write (which only
// takes entries older than an hour, since a younger one may belong to a
// live writer), this assumes nobody else is writing under root: call it
// while holding whatever lock makes that true — a registry server at
// startup, once it holds its storage lock.
func RemoveTempFiles(root string) (removed int, err error) {
	var errs []error
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			errs = append(errs, err)
			return nil
		}
		if path == root || !isTempName(d.Name()) {
			return nil
		}
		if err := os.RemoveAll(path); err != nil {
			errs = append(errs, err)
		} else {
			removed++
		}
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	if errors.Is(walkErr, fs.ErrNotExist) {
		walkErr = nil
	}
	return removed, errors.Join(append(errs, walkErr)...)
}

// CleanTemps removes every temporary file and directory left under the
// layout root by interrupted writes (see RemoveTempFiles, including when it
// is safe to call).
func (l Layout) CleanTemps() (int, error) {
	return RemoveTempFiles(l.Root)
}
