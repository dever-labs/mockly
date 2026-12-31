package pack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"time"
)

// Yanks, removals and deprecations.
//
// The served index.json carries them (see IndexVersion.Yanked, Removed and
// Index.Deprecated), but it is not their record: an index can be lost or
// rebuilt from the version directories (see Reconcile), and a removed
// version has no directory left to rebuild it from. The durable record is a
// sidecar file per pack outside the served tree,
//
//	<Root>/_state/v1/packs/{namespace}/{name}/yanks.json
//
// which Reconcile applies to the index whenever the two disagree. The served
// tree stays exactly what a static file server would serve.

// stateDirName is the directory under a layout's root that holds the
// registry's per-pack records that are not served.
const stateDirName = "_state"

const stateFileName = "yanks.json"

// maxStateBytes caps a yanks.json (it is the registry's own file; the cap
// only keeps a damaged one from being read whole).
const maxStateBytes = 8 << 20

// ErrVersionRemoved is returned (wrapped) for a version the registry
// operator removed: it can't be published again, and its files are gone.
var ErrVersionRemoved = errors.New("version was removed from the registry")

// PackState is the durable record of one pack's yanks, removals and
// deprecation.
type PackState struct {
	Versions   map[string]*VersionState `json:"versions,omitempty"`
	Deprecated *Deprecation             `json:"deprecated,omitempty"`
}

// VersionState is the record of one yanked (and possibly removed) version.
type VersionState struct {
	Yanked bool      `json:"yanked"`
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
	By     string    `json:"by,omitempty"`
	// Removed versions keep what their index entry said, so the tombstone
	// can be rebuilt after the files (and the index) are gone.
	Removed       bool      `json:"removed,omitempty"`
	RemovedReason string    `json:"removed_reason,omitempty"`
	RemovedAt     time.Time `json:"removed_at,omitzero"`
	SHA256        string    `json:"sha256,omitempty"`
	PublishedAt   time.Time `json:"published_at,omitzero"`
}

func (l Layout) statePath(namespace, name string) string {
	return filepath.Join(l.Root, stateDirName, "v1", "packs", namespace, name, stateFileName)
}

// ReadState returns a pack's record (empty if it has none).
func (l Layout) ReadState(namespace, name string) (*PackState, error) {
	return readState(l.statePath(namespace, name))
}

func readState(path string) (*PackState, error) {
	data, err := readCapped(path, maxStateBytes)
	if errors.Is(err, os.ErrNotExist) {
		return &PackState{}, nil
	}
	if err != nil {
		return nil, err
	}
	var st PackState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("pack: %s is damaged (%w); restore it from a backup — it is the only record of which versions were yanked or removed", path, err)
	}
	return &st, nil
}

func writeState(path string, st *PackState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // nothing secret in it
		return err
	}
	data, err := marshalJSON(st)
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, data)
}

// applyState makes ix say what st records, adding a tombstone for every
// removed version the index no longer lists. It reports whether ix changed.
func applyState(ix *Index, st *PackState) bool {
	before := snapshotFlags(ix)
	for i := range ix.Versions {
		v := &ix.Versions[i]
		vs := st.Versions[v.Tag]
		v.Yanked, v.YankedReason, v.Removed = false, "", false
		if vs != nil && (vs.Yanked || vs.Removed) {
			v.Yanked, v.YankedReason, v.Removed = true, vs.Reason, vs.Removed
		}
	}
	tags := make([]string, 0, len(st.Versions))
	for tag := range st.Versions {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	for _, tag := range tags {
		vs := st.Versions[tag]
		if vs.Removed && ix.Find(tag) == nil && isSemver(tag) {
			ix.Versions = append(ix.Versions, IndexVersion{Tag: tag, PublishedAt: vs.PublishedAt.UTC(), SHA256: vs.SHA256, Yanked: true, YankedReason: vs.Reason, Removed: true})
		}
	}
	ix.Deprecated = st.Deprecated
	return !reflect.DeepEqual(before, snapshotFlags(ix))
}

type flagSnapshot struct {
	versions   []IndexVersion
	deprecated *Deprecation
}

func snapshotFlags(ix *Index) flagSnapshot {
	var d *Deprecation
	if ix.Deprecated != nil {
		c := *ix.Deprecated
		d = &c
	}
	return flagSnapshot{versions: append([]IndexVersion(nil), ix.Versions...), deprecated: d}
}

// removeVersionFiles deletes a removed version's directory: renamed out of
// the way first (so a reader sees the whole version or nothing), then
// deleted. The caller holds the pack lock.
func removeVersionFiles(dir, tag string) error {
	verDir := filepath.Join(dir, tag)
	if _, err := os.Lstat(verDir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	aside, err := os.MkdirTemp(dir, "."+tag+tempMarker+"removed-*")
	if err != nil {
		return err
	}
	if err := os.Rename(verDir, filepath.Join(aside, tag)); err != nil {
		os.Remove(aside) //nolint:errcheck,gosec // empty
		return err
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	return os.RemoveAll(aside)
}

// ErrNoSuchPack is returned by UpdateState for a pack the layout doesn't
// hold.
var ErrNoSuchPack = errors.New("no such pack")

// UpdateState changes a pack's yank, removal and deprecation record under
// the pack's write lock: fn is given the reconciled index and the record,
// and changes the record (an error from it changes nothing). The record is
// written first, then the index made to agree with it, then the files of
// every removed version deleted — so a crash at any point leaves a state a
// reconcile completes. It returns the new index. An index that would grow
// over what clients read is refused (wrapping ErrInvalidPack) before
// anything is written.
func (l Layout) UpdateState(namespace, name string, fn func(ix *Index, st *PackState) error) (*Index, error) {
	if !segmentRe.MatchString(namespace) || !segmentRe.MatchString(name) {
		return nil, fmt.Errorf("pack: invalid pack name %q", truncateForError(namespace+"/"+name))
	}
	dir := l.packDir(namespace, name)
	if _, err := os.Stat(filepath.Join(dir, IndexFileName)); errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoSuchPack
	}
	unlock, err := lockPack(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
	repo := namespace + "/" + name
	ix, _, err := l.reconcileLocked(dir, repo, true)
	if err != nil {
		return nil, err
	}
	path := l.statePath(namespace, name)
	st, err := readState(path)
	if err != nil {
		return nil, err
	}
	if st.Versions == nil {
		st.Versions = map[string]*VersionState{}
	}
	if err := fn(ix, st); err != nil {
		return nil, err
	}
	applyState(ix, st)
	if err := ix.normalize(); err != nil {
		return nil, err
	}
	indexJSON, err := marshalJSON(ix)
	if err != nil {
		return nil, err
	}
	if len(indexJSON) > maxIndexBytes {
		return nil, fmt.Errorf("%w: %s would be %d bytes, over the %d-byte limit clients read; use a shorter reason", ErrInvalidPack, IndexFileName, len(indexJSON), maxIndexBytes)
	}
	if err := writeState(path, st); err != nil {
		return nil, err
	}
	if raw, err := os.ReadFile(filepath.Join(dir, IndexFileName)); err != nil || !bytes.Equal(raw, indexJSON) { //nolint:gosec // under the layout root
		if err := WriteFileAtomic(filepath.Join(dir, IndexFileName), indexJSON); err != nil {
			return nil, err
		}
	}
	for tag, vs := range st.Versions {
		if vs.Removed {
			if err := removeVersionFiles(dir, tag); err != nil {
				return nil, err
			}
		}
	}
	return ix, nil
}

// ── resolving ───────────────────────────────────────────────────────────

// RemovedError is the error for resolving a version the registry removed.
type RemovedError struct {
	Ref    string // host/namespace/name:tag
	Reason string
}

func (e *RemovedError) Error() string {
	msg := fmt.Sprintf("pack: %s was removed from the registry", e.Ref)
	if e.Reason != "" {
		msg += ": " + e.Reason
	}
	return msg + " — its files are gone and the tag can't be published again; pick another version"
}

func (e *RemovedError) Is(target error) bool { return target == ErrVersionRemoved }

// errNotListed is matched by ResolveIndex's error for an exact tag the
// index doesn't list.
var errNotListed = errors.New("pack: version not listed")

// ResolveIndex resolves ref against a pack's index: "latest" and ranges
// skip yanked versions; an exact tag resolves even when yanked (the caller
// warns) and fails when the version was removed.
func ResolveIndex(ref Reference, ix *Index) (string, error) {
	if ref.IsExact() {
		v := ix.Find(ref.Tag)
		switch {
		case v == nil:
			return "", fmt.Errorf("%w: %s has no published version %s", errNotListed, ref.Repository(), ref.Tag)
		case v.Removed:
			return "", &RemovedError{Ref: ref.RepositoryRef() + ":" + ref.Tag, Reason: v.YankedReason}
		}
		return ref.Tag, nil
	}
	tag, err := ResolveTag(ref, ix.Available())
	if err == nil {
		return tag, nil
	}
	// Say so when it is the yanks that leave nothing to resolve to.
	if yanked, yerr := ResolveTag(ref, ix.Tags()); yerr == nil {
		return "", fmt.Errorf("pack: %s: every version matching %q is yanked (the newest is %s); pin an exact version to use a yanked one anyway", ref.Repository(), ref.Tag, yanked)
	}
	return "", err
}

// yankWarnings returns the warnings about using tag of ref's pack: that it
// is yanked, and that the pack is deprecated.
func yankWarnings(label string, ix *Index, tag string, locked bool) []string {
	var out []string
	if v := ix.Find(tag); v != nil && v.Yanked && !v.Removed {
		what := "is yanked"
		if locked {
			what = "is pinned in " + LockFileName + " but was yanked"
		}
		msg := fmt.Sprintf("%s %s", label, what)
		if v.YankedReason != "" {
			msg += ": " + v.YankedReason
		}
		out = append(out, msg+" — move to another version (`mockly update`, or edit the tag)")
	}
	if ix.Deprecated != nil {
		msg := ix.Name + " is deprecated"
		if ix.Deprecated.Message != "" {
			msg += ": " + ix.Deprecated.Message
		}
		out = append(out, msg)
	}
	return out
}

// YankedError is the error --deny-yanked turns a yanked version into.
type YankedError struct {
	Ref    string
	Reason string
}

func (e *YankedError) Error() string {
	msg := fmt.Sprintf("pack: %s is yanked", e.Ref)
	if e.Reason != "" {
		msg += " (" + e.Reason + ")"
	}
	return msg + " and yanked versions are refused (--deny-yanked)"
}

// checkYanked reports, for a version resolved or pinned from ix, what the
// user must know: it warns about a yanked version and a deprecated pack,
// and with deny refuses a yanked version. ix may be nil (it could not be
// fetched), in which case nothing is known and nothing is said.
func (in *Installer) checkYanked(ref Reference, tag string, ix *Index, locked, deny bool) error {
	if ix == nil {
		return nil
	}
	label := ref.RepositoryRef() + ":" + tag
	if v := ix.Find(tag); deny && v != nil && v.Yanked {
		return &YankedError{Ref: label, Reason: v.YankedReason}
	}
	for _, w := range yankWarnings(label, ix, tag, locked) {
		Warning(w)
	}
	return nil
}

// indexBestEffort fetches ref's index for warnings only; a failure is not
// an error (a static host without the new fields, a flaky network: the
// install goes ahead exactly as before).
func (in *Installer) indexBestEffort(ctx context.Context, ref Reference) *Index {
	ix, err := in.Client.FetchIndex(ctx, ref)
	if err != nil {
		return nil
	}
	return ix
}
