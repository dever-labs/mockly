package pack

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/Masterminds/semver/v3"
	yaml "gopkg.in/yaml.v3"
)

// PackFileName is the required metadata file at the root of a pack source
// directory.
const PackFileName = "pack.yaml"

// DefaultEntrypoint is the mock definition file packed when PackFile.Entrypoint
// is unset.
const DefaultEntrypoint = "mockly.yaml"

// PackFile is the authored metadata for a pack source directory (pack.yaml).
// It carries the human-provided fields (description/license/tags/owner), the
// entrypoint mock file, and an explicit allow-list of additional files to
// bundle. Nothing outside the entrypoint is packed unless it is listed under
// Include — an allow-list, not an ignore-list, so stray local files never leak
// into a published pack.
type PackFile struct {
	Description string   `yaml:"description,omitempty"`
	License     string   `yaml:"license,omitempty"`
	Tags        []string `yaml:"tags,omitempty"`
	// Owner is an optional free-form owning team/identity recorded in
	// info.json. On the public registry the authoritative owner is the
	// namespace account; this is advisory metadata for self-hosted registries.
	Owner string `yaml:"owner,omitempty"`
	// Entrypoint is the mock definition file packed as the pack's root config.
	// Defaults to DefaultEntrypoint.
	Entrypoint string `yaml:"entrypoint,omitempty"`
	// MocklyMinVersion, if set, is surfaced in manifest.json so a consumer can
	// fail fast when its Mockly binary is too old for the pack.
	MocklyMinVersion string `yaml:"mockly_min_version,omitempty"`
	// Include is the explicit allow-list of extra files (globs, relative to
	// the pack source dir) bundled alongside the entrypoint.
	Include []string `yaml:"include,omitempty"`
}

// EntrypointOrDefault returns the configured entrypoint, or DefaultEntrypoint.
func (p *PackFile) EntrypointOrDefault() string {
	if p.Entrypoint != "" {
		return p.Entrypoint
	}
	return DefaultEntrypoint
}

// LoadPackFile reads and validates pack.yaml from a pack source directory.
func LoadPackFile(dir string) (*PackFile, error) {
	path := filepath.Join(dir, PackFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("pack: %s not found in %q (run `mockly new` to scaffold one)", PackFileName, dir)
		}
		return nil, fmt.Errorf("pack: reading %s: %w", path, err)
	}
	// Strict: a misspelt key ("descriptionn", "includes") would otherwise be
	// dropped without a word, and the pack built without what it was meant
	// to say.
	var pf PackFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&pf); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("pack: parsing %s: %w", path, unknownKeyError(err))
	}
	// One document: the decoder stops at the first "---", so a second
	// document — whatever it says, valid or not — would be dropped just as
	// silently as a misspelt key.
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("pack: parsing %s: it has more than one YAML document (a \"---\" separator); %s must be a single document", path, PackFileName)
	}
	if err := pf.Validate(); err != nil {
		return nil, fmt.Errorf("pack: invalid %s: %w", path, err)
	}
	return &pf, nil
}

var unknownFieldRe = regexp.MustCompile(`^line (\d+): field (.+) not found in type `)

// unknownKeyError rewords the YAML decoder's "field x not found in type
// pack.PackFile" into something an author can act on: the key, its line and
// the keys pack.yaml does have.
func unknownKeyError(err error) error {
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return err
	}
	var known []string
	t := reflect.TypeOf(PackFile{})
	for i := 0; i < t.NumField(); i++ {
		known = append(known, yamlName(t.Field(i).Tag.Get("yaml")))
	}
	msgs := make([]string, len(te.Errors))
	for i, e := range te.Errors {
		if m := unknownFieldRe.FindStringSubmatch(e); m != nil {
			e = fmt.Sprintf("line %s: unknown key %q (the keys of %s are: %s)", m[1], m[2], PackFileName, strings.Join(known, ", "))
		}
		msgs[i] = e
	}
	return errors.New(strings.Join(msgs, "; "))
}

// Validate checks static invariants that don't require touching the filesystem
// (glob matching is checked later, at build time).
func (p *PackFile) Validate() error {
	ep := p.EntrypointOrDefault()
	if isAbsAnywhere(ep) {
		return fmt.Errorf("entrypoint %q must be a relative path", ep)
	}
	if esc, _ := escapesRoot(ep); esc {
		return fmt.Errorf("entrypoint %q must stay within the pack directory", ep)
	}
	if p.MocklyMinVersion != "" {
		if _, err := semver.NewVersion(p.MocklyMinVersion); err != nil {
			return fmt.Errorf("mockly_min_version %q is not a version (expected e.g. 1.4.0)", p.MocklyMinVersion)
		}
	}
	for _, g := range p.Include {
		if isAbsAnywhere(g) {
			return fmt.Errorf("include glob %q must be a relative path", g)
		}
		if esc, _ := escapesRoot(g); esc {
			return fmt.Errorf("include glob %q must stay within the pack directory", g)
		}
	}
	return nil
}

// escapesRoot reports whether a cleaned relative path would resolve outside its
// root directory (equals ".." or starts with "../"). The cleaned path is
// returned for the caller's convenience.
//
// pack.yaml is the same file on every OS, so a backslash counts as a
// separator wherever the check runs: `..\x` climbs out on Windows, and a pack.yaml
// must not be accepted on one OS and refused on another.
func escapesRoot(rel string) (bool, string) {
	clean := filepath.Clean(rel)
	slashed := path.Clean(strings.ReplaceAll(rel, `\`, "/"))
	esc := slashed == ".." || strings.HasPrefix(slashed, "../")
	return esc, clean
}

// isAbsAnywhere reports whether p is absolute, or anchored to a drive or
// root, on any OS mockly runs on: `/x` and `\x` (the current drive's root on
// Windows), `C:\x` and `C:x` (a drive, absolute or relative to that
// drive's working directory) and `\\server\share` (UNC). filepath.IsAbs
// alone misses "/x" on Windows and everything with a drive on Linux.
func isAbsAnywhere(p string) bool {
	if filepath.IsAbs(p) || filepath.VolumeName(p) != "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return true
	}
	return len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z'))
}
