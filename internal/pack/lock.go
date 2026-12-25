package pack

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
	ManifestIntegrity string `yaml:"manifest_integrity"` // sha256- of manifest.json
}

// LoadLock reads mockly.lock. A missing file is not an error: it returns
// (nil, nil), signalling "no lock yet" so callers can resolve and create one.
// A file with nothing in it is no lock yet either, but one that exists: it
// loads as an empty lockfile (which --frozen-lockfile rejects as such, see
// CheckDrift).
func LoadLock(path string) (*LockFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("pack: reading %s: %w", path, err)
	}
	var lf LockFile
	if len(bytes.TrimSpace(data)) > 0 {
		if err := yaml.Unmarshal(data, &lf); err != nil {
			return nil, fmt.Errorf("pack: parsing %s: %w", path, err)
		}
	}
	if lf.Version == 0 && len(lf.Packs) == 0 {
		// Nothing in it at all (zero bytes, whitespace, only comments — a
		// `touch mockly.lock`, or a write cut short by an older version): a
		// lock that pins nothing, to be filled in by the next resolve.
		return &LockFile{Version: LockVersion}, nil
	}
	if lf.Version != LockVersion {
		return nil, fmt.Errorf("pack: %s has unsupported version %d (expected %d)", path, lf.Version, LockVersion)
	}
	return &lf, nil
}

// Save writes the lockfile to path, atomically: a crash or a full disk leaves
// the previous lockfile intact rather than a truncated one.
func (l *LockFile) Save(path string) error {
	if l.Version == 0 {
		l.Version = LockVersion
	}
	data, err := yaml.Marshal(l)
	if err != nil {
		return fmt.Errorf("pack: marshaling lock: %w", err)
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

// CheckDrift implements the one-directional --frozen-lockfile check: every pack
// declared in mockly.yaml's packs: must have a lock entry whose as-written tag
// matches. Extra lock entries that packs: does not mention (e.g. from an ad-hoc
// `mockly fetch <ref>`) are harmless and ignored.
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
