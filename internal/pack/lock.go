package pack

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	yaml "gopkg.in/yaml.v3"
)

// LockFileName is the default lockfile name, committed alongside mockly.yaml.
const LockFileName = "mockly.lock"

// LockVersion is the current mockly.lock schema version.
const LockVersion = 1

// integrityPrefix is the digest algorithm label used in lock integrity
// strings, e.g. "sha256-<hex>".
const integrityPrefix = "sha256-"

// LockFile is the parsed mockly.lock: the resolved, digest-pinned record of
// every pack a config depends on. It contains no secrets — only refs and
// content digests — so it is safe to commit.
//
// On disk it is YAML with exactly this shape:
//
//	version: 1
//	packs:
//	    - ref: registry.example/team/api
//	      tag: ^1.0.0
//	      resolved_tag: 1.2.0
//	      integrity: sha256-<64 hex digits>
//	      manifest_integrity: sha256-<64 hex digits>
//	# End of mockly.lock. mockly refuses a lock without this line (a truncated one).
//	end: true
//
// The last line is the point of the format. A lock that lost its tail —
// a write cut short, a bad merge, an editor mishap — is otherwise perfectly
// valid YAML that simply pins fewer packs, and the next run would quietly
// resolve the missing ones afresh, to whatever is newest. With the end
// marker required, and required to be last, no prefix of a lock is a lock.
//
// It is a constant marker and not a checksum of the entries on purpose: a
// lockfile is merged by git and, occasionally, edited by hand (deleting one
// pack's entry is how a deliberately republished version is accepted). A
// checksum would turn every merge of two branches that each added a pack
// into a conflict, and every hand edit into a "damaged" file whose only cure
// is deleting the lock and re-pinning everything — the opposite of what a
// lock is for. Damage in the middle of the file is caught by reading it
// strictly instead: unknown or duplicate keys, a missing field, and a ref,
// tag or digest that is not well-formed are all errors.
type LockFile struct {
	Version int         `yaml:"version"`
	Packs   []LockEntry `yaml:"packs"`
}

// LockEntry pins one pack: the tag/range as written in mockly.yaml, the
// concrete tag it resolved to, and the verified content digests.
type LockEntry struct {
	Ref               string `yaml:"ref"`                // host/namespace/name (no tag)
	Tag               string `yaml:"tag"`                // as written: "", "latest", "2.3.0", "^2.3.0"
	ResolvedTag       string `yaml:"resolved_tag"`       // concrete tag actually used
	Integrity         string `yaml:"integrity"`          // sha256- of pack.tar.gz
	ManifestIntegrity string `yaml:"manifest_integrity"` // sha256- of manifest.json; may be empty
}

// lockEndComment precedes the end marker in a written lock.
const lockEndComment = "# End of mockly.lock. mockly refuses a lock without this line (a truncated one).\n"

// ErrLockDamaged is matched (errors.Is) by every error LoadLock returns for
// a mockly.lock that exists but is not a complete, well-formed lock.
var ErrLockDamaged = errors.New("lock file is damaged")

// ErrLockEmpty is matched, in addition to ErrLockDamaged, when the file has
// nothing in it at all (zero bytes or only white space). A caller for which
// no pack is declared may treat that as "no lock".
var ErrLockEmpty = errors.New("lock file is empty")

// lockError is a mockly.lock that can't be used: what is wrong, and what to
// do about it.
type lockError struct {
	path   string
	reason string
	empty  bool
}

func (e *lockError) Error() string {
	if strings.HasPrefix(e.reason, lockFromTheFuture) {
		return fmt.Sprintf("pack: %s %s — upgrade mockly to use it", e.path, e.reason)
	}
	return fmt.Sprintf("pack: %s %s — restore it from version control, or delete it and run `mockly fetch` to resolve and pin the declared packs again",
		e.path, e.reason)
}

// lockFromTheFuture starts the reason for a lock of a newer format.
const lockFromTheFuture = "was written by a newer mockly"

func (e *lockError) Is(target error) bool {
	return target == ErrLockDamaged || (e.empty && target == ErrLockEmpty)
}

// LoadLock reads mockly.lock. A missing file is not an error: it returns
// (nil, nil), signalling "no lock yet" so callers can resolve and create one.
//
// A file that exists must be a complete lock. Anything else — an empty file,
// one that does not end with the end marker (see LockFile), unknown or
// repeated keys, an entry with a missing or malformed field — is an error
// matching ErrLockDamaged that names the file and says how to recover. It is
// never read as "a lock that pins less": that is how a truncated lock used
// to move every pack it had lost to the newest version without a word.
func LoadLock(path string) (*LockFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("pack: reading %s: %w", path, err)
	}
	lf, reason := parseLock(data)
	if reason != "" {
		return nil, &lockError{path: path, reason: reason, empty: reason == lockIsEmpty}
	}
	return lf, nil
}

// lockIsEmpty is the reason for a lock file with nothing in it.
const lockIsEmpty = "is empty: it exists but pins nothing (it was emptied, or never written)"

// parseLock reads a lock strictly. reason says what is wrong with it, as a
// phrase to follow the file's name, or is "".
func parseLock(data []byte) (lf *LockFile, reason string) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, lockIsEmpty
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
		return nil, lockIsEmpty // only comments
	} else if err != nil {
		return nil, fmt.Sprintf("is damaged: it is not valid YAML (%v)", err)
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, "is damaged: it holds more than one YAML document"
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, "is damaged: it is not a mapping with the keys version, packs and end"
	}
	root := doc.Content[0]
	lf = &LockFile{}
	seen := map[string]bool{}
	ended := false
	for i := 0; i+1 < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if key.Kind != yaml.ScalarNode || seen[key.Value] {
			return nil, fmt.Sprintf("is damaged: line %d repeats a key or has one that is not a plain name", key.Line)
		}
		seen[key.Value] = true
		if ended {
			return nil, fmt.Sprintf("is damaged: there is content after the end marker (line %d)", key.Line)
		}
		switch key.Value {
		case "version":
			if err := value.Decode(&lf.Version); err != nil || value.Kind != yaml.ScalarNode {
				return nil, fmt.Sprintf("is damaged: its version (line %d) is not a number", value.Line)
			}
		case "packs":
			if value.Kind == yaml.ScalarNode && value.Tag == "!!null" {
				continue // a bare "packs:" is an empty list
			}
			if value.Kind != yaml.SequenceNode {
				return nil, fmt.Sprintf("is damaged: packs (line %d) is not a list", value.Line)
			}
			refs := map[string]bool{}
			for _, item := range value.Content {
				e, why := parseLockEntry(item)
				if why != "" {
					return nil, fmt.Sprintf("is damaged: the entry at line %d %s", item.Line, why)
				}
				if refs[e.Ref] {
					return nil, fmt.Sprintf("is damaged: it has two entries for %s (line %d)", e.Ref, item.Line)
				}
				refs[e.Ref] = true
				lf.Packs = append(lf.Packs, e)
			}
		case "end":
			if value.Kind != yaml.ScalarNode || value.Tag != "!!bool" || value.Value != "true" {
				return nil, fmt.Sprintf("is damaged: its end marker (line %d) is not `end: true`", value.Line)
			}
			ended = true
		default:
			return nil, fmt.Sprintf("is damaged: it has an unknown key %q (line %d)", truncateForError(key.Value), key.Line)
		}
	}
	switch {
	case !seen["version"]:
		return nil, "is damaged: it has no version"
	case lf.Version > LockVersion:
		return nil, fmt.Sprintf("%s (it has version %d; this mockly reads version %d)", lockFromTheFuture, lf.Version, LockVersion)
	case lf.Version != LockVersion:
		return nil, fmt.Sprintf("is damaged: it has the unsupported version %d (expected %d)", lf.Version, LockVersion)
	case !seen["packs"]:
		return nil, "is damaged: it has no packs list"
	case !ended:
		return nil, "is incomplete: it does not end with the line `end: true`, so it was cut short (or written by a pre-release mockly)"
	}
	return lf, ""
}

// parseLockEntry reads one entry of the packs list. why says what is wrong
// with it, as a phrase to follow "the entry at line N", or is "".
func parseLockEntry(item *yaml.Node) (e LockEntry, why string) {
	if item.Kind != yaml.MappingNode {
		return e, "is not a mapping"
	}
	fields := map[string]*string{
		"ref": &e.Ref, "tag": &e.Tag, "resolved_tag": &e.ResolvedTag, "integrity": &e.Integrity, "manifest_integrity": &e.ManifestIntegrity,
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(item.Content); i += 2 {
		key, value := item.Content[i], item.Content[i+1]
		field, known := fields[key.Value]
		switch {
		case key.Kind != yaml.ScalarNode || !known:
			return e, fmt.Sprintf("has an unknown key %q", truncateForError(key.Value))
		case seen[key.Value]:
			return e, fmt.Sprintf("has the key %q twice", key.Value)
		case value.Kind != yaml.ScalarNode:
			return e, fmt.Sprintf("has a %s that is not a plain value", key.Value)
		}
		seen[key.Value] = true
		if value.Tag != "!!null" {
			*field = value.Value
		}
	}
	for _, required := range []string{"ref", "tag", "resolved_tag", "integrity"} {
		if !seen[required] {
			return e, fmt.Sprintf("has no %s", required)
		}
	}
	return e, e.problem()
}

// problem says what is malformed about an entry's values, or "".
func (e LockEntry) problem() string {
	parts := strings.Split(e.Ref, "/")
	if len(parts) != 3 || validateHost(parts[0]) != nil || !segmentRe.MatchString(parts[1]) || !segmentRe.MatchString(parts[2]) {
		return fmt.Sprintf("has the ref %q, which is not host/namespace/name", truncateForError(e.Ref))
	}
	if err := validateTag(e.Tag, e.Ref); err != nil {
		if why := tagProblem(strings.TrimLeft(e.Tag, "^~")); why != "" && len(e.Tag) <= maxTagLen {
			return fmt.Sprintf("(%s) has the tag %q, which is not a version, a ^ or ~ range, or latest: %s", e.Ref, e.Tag, why)
		}
		return fmt.Sprintf("(%s) has the tag %q, which is not a version, a ^ or ~ range, or latest", e.Ref, truncateForError(e.Tag))
	}
	if !isSemver(e.ResolvedTag) {
		if why := tagProblem(e.ResolvedTag); why != "" && len(e.ResolvedTag) <= maxTagLen {
			return fmt.Sprintf("(%s) has the resolved_tag %q, which is not a version: %s", e.Ref, e.ResolvedTag, why)
		}
		return fmt.Sprintf("(%s) has the resolved_tag %q, which is not a version", e.Ref, truncateForError(e.ResolvedTag))
	}
	if _, err := integrityHex(e.Integrity); err != nil {
		return fmt.Sprintf("(%s) has the integrity %q, which is not sha256-<64 hex digits>", e.Ref, truncateForError(e.Integrity))
	}
	if e.ManifestIntegrity != "" {
		if _, err := integrityHex(e.ManifestIntegrity); err != nil {
			return fmt.Sprintf("(%s) has the manifest_integrity %q, which is not sha256-<64 hex digits>", e.Ref, truncateForError(e.ManifestIntegrity))
		}
	}
	return ""
}

// Save writes the lockfile to path, atomically: a crash or a full disk leaves
// the previous lockfile intact rather than a truncated one. What is written
// always loads again: a lock holding an entry LoadLock would refuse (a
// malformed ref or digest) is not written at all.
func (l *LockFile) Save(path string) error {
	if l.Version == 0 {
		l.Version = LockVersion
	}
	packs := l.Packs
	if packs == nil {
		packs = []LockEntry{}
	}
	data, err := yaml.Marshal(struct {
		Version int         `yaml:"version"`
		Packs   []LockEntry `yaml:"packs"`
	}{l.Version, packs})
	if err != nil {
		return fmt.Errorf("pack: marshaling lock: %w", err)
	}
	data = append(data, lockEndComment+"end: true\n"...)
	if _, reason := parseLock(data); reason != "" {
		return fmt.Errorf("pack: not writing %s: it would not load again (%s)", path, strings.TrimPrefix(reason, "is damaged: "))
	}
	if err := WriteFileAtomic(path, data); err != nil {
		return fmt.Errorf("pack: writing %s: %w", path, err)
	}
	return nil
}

// Clone returns an independent copy of the lockfile (nil for nil).
func (l *LockFile) Clone() *LockFile {
	if l == nil {
		return nil
	}
	return &LockFile{Version: l.Version, Packs: slices.Clone(l.Packs)}
}

// Equal reports whether two lockfiles pin the same things. A nil lockfile
// (no mockly.lock) equals nothing, not even an empty one: saving an empty
// lock still creates the file.
func (l *LockFile) Equal(o *LockFile) bool {
	if l == nil || o == nil {
		return false
	}
	return l.Version == o.Version && slices.Equal(l.Packs, o.Packs)
}

// Find returns the entry for a host-qualified, tag-less ref (host/namespace/
// name), or nil if absent.
func (l *LockFile) Find(repoRef string) *LockEntry {
	if l == nil {
		return nil
	}
	for i := range l.Packs {
		if l.Packs[i].Ref == repoRef {
			return &l.Packs[i]
		}
	}
	return nil
}

// Upsert inserts or replaces the entry for e.Ref, keeping Packs sorted by ref
// for a stable, diff-friendly lockfile.
func (l *LockFile) Upsert(e LockEntry) {
	if l.Version == 0 {
		l.Version = LockVersion
	}
	for i := range l.Packs {
		if l.Packs[i].Ref == e.Ref {
			l.Packs[i] = e
			return
		}
	}
	// Insert in sorted position.
	idx := len(l.Packs)
	for i := range l.Packs {
		if l.Packs[i].Ref > e.Ref {
			idx = i
			break
		}
	}
	l.Packs = append(l.Packs, LockEntry{})
	copy(l.Packs[idx+1:], l.Packs[idx:])
	l.Packs[idx] = e
}

// Extras returns the entries of packs that declared does not name: packs
// removed from packs:, or untracked extras an earlier `mockly fetch <ref>`
// recorded. Nothing uses them; `mockly fetch` and `mockly update` drop them
// (see InstallOptions.Prune), and --frozen-lockfile warns about them.
func (l *LockFile) Extras(declared []Reference) []LockEntry {
	if l == nil {
		return nil
	}
	var out []LockEntry
	for _, e := range l.Packs {
		if !slices.ContainsFunc(declared, func(r Reference) bool { return r.RepositoryRef() == e.Ref }) {
			out = append(out, e)
		}
	}
	return out
}

// CheckDrift implements the one-directional --frozen-lockfile check: every pack
// declared in mockly.yaml's packs: must have a lock entry whose as-written tag
// matches. Extra lock entries that packs: does not mention (see Extras) are
// not an error: Install warns about them.
func (l *LockFile) CheckDrift(declared []Reference) error {
	if l == nil {
		return fmt.Errorf("pack: %s is missing (run `mockly start` once to create it, then commit it)", LockFileName)
	}
	if len(l.Packs) == 0 && len(declared) > 0 {
		return fmt.Errorf("pack: %s is empty: it pins none of the %d pack(s) %s declares (run `mockly fetch` to fill it in, then commit it)", LockFileName, len(declared), "mockly.yaml")
	}
	for _, ref := range declared {
		e := l.Find(ref.RepositoryRef())
		if e == nil {
			return fmt.Errorf("pack: %s declares %s but %s has no entry for it", "mockly.yaml", ref.RepositoryRef(), LockFileName)
		}
		if e.Tag != ref.Tag {
			return fmt.Errorf("pack: %s tag for %s is %q but %s pins %q", "mockly.yaml", ref.RepositoryRef(), ref.Tag, LockFileName, e.Tag)
		}
	}
	return nil
}

// FormatIntegrity renders a sha256 hex digest as a lock integrity string.
func FormatIntegrity(sha256hex string) string {
	return integrityPrefix + sha256hex
}

// DigestBytes returns the integrity string for data.
func DigestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return FormatIntegrity(hex.EncodeToString(sum[:]))
}

// IntegrityError reports content whose digest is not the one expected.
type IntegrityError struct {
	Want, Got string // "sha256-<hex>"
}

func (e *IntegrityError) Error() string {
	return fmt.Sprintf("pack: integrity mismatch: expected %s, got %s", e.Want, e.Got)
}

// VerifyIntegrity checks that data matches the given integrity string, which
// must be of the form "sha256-<hex>". A mismatch is an *IntegrityError.
func VerifyIntegrity(data []byte, integrity string) error {
	if !strings.HasPrefix(integrity, integrityPrefix) {
		return fmt.Errorf("pack: unsupported integrity %q (expected %q prefix)", integrity, integrityPrefix)
	}
	if got := DigestBytes(data); got != integrity {
		return &IntegrityError{Want: integrity, Got: got}
	}
	return nil
}
