package pack

import (
	"fmt"
	"os"
	"path/filepath"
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
	var pf PackFile
	if err := yaml.Unmarshal(data, &pf); err != nil {
		return nil, fmt.Errorf("pack: parsing %s: %w", path, err)
	}
	if err := pf.Validate(); err != nil {
		return nil, fmt.Errorf("pack: invalid %s: %w", path, err)
	}
	return &pf, nil
}

// Validate checks static invariants that don't require touching the filesystem
// (glob matching is checked later, at build time).
func (p *PackFile) Validate() error {
	ep := p.EntrypointOrDefault()
	if filepath.IsAbs(ep) {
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
		if filepath.IsAbs(g) {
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
func escapesRoot(rel string) (bool, string) {
	clean := filepath.Clean(rel)
	esc := clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator))
	return esc, clean
}
