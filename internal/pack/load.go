package pack

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/configgen"
)

// LoadPackConfig loads an installed pack's entrypoint as untrusted input and
// returns a fully resolved config ready to merge, plus any non-fatal
// warnings. A pack is third-party content, so on top of the usual load:
//
//   - it is read with config.LoadSandboxed: "${VAR}" never sees the user's
//     environment, and includes stay inside the pack;
//   - every file it references (openapi/asyncapi/proto specs, TLS
//     cert/key) must be a relative path to a file bundled in the pack —
//     never an absolute path or one that climbs out of it — and is rebased
//     onto the pack's cache directory (HTTP body files are already confined
//     to the pack by the loader);
//   - settings that write to the user's disk are dropped: HTTP record mode
//     and a NATS JetStream store_dir;
//   - a pack can't declare packs: of its own (no transitive packs);
//   - it must be a valid config in its own right (config.Validate), and its
//     HTTP mocks may only name listeners the pack itself declares — checked
//     here so a defective pack is reported as such, by name, rather than as
//     a validation error in the user's own config after the merge.
func LoadPackConfig(p *CachedPack, label string) (*config.Config, []string, error) {
	// The loader treats a missing file as an empty config, which here would
	// silently serve a pack with no mocks at all.
	if fi, err := os.Stat(p.EntrypointPath()); err != nil || !fi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("pack %s: its entrypoint %q is missing from the local cache (%s); run `mockly cache clean` and start again to re-download it",
			label, p.Manifest.Entrypoint, p.Dir)
	}
	cfg, err := config.LoadSandboxed(p.EntrypointPath())
	if err != nil {
		return nil, nil, fmt.Errorf("pack %s: %w", label, err)
	}
	if len(cfg.Packs) > 0 {
		return nil, nil, fmt.Errorf("pack %s declares packs: of its own; packs can't depend on other packs", label)
	}

	var warnings []string
	if h := cfg.Protocols.HTTP; h != nil && h.Record != nil && h.Record.Enabled {
		h.Record = nil
		warnings = append(warnings, fmt.Sprintf("pack %s: ignoring http.record (a pack can't enable record mode)", label))
	}
	if n := cfg.Protocols.NATS; n != nil && n.JetStream != nil && n.JetStream.StoreDir != "" {
		n.JetStream.StoreDir = ""
		warnings = append(warnings, fmt.Sprintf("pack %s: ignoring nats.jetstream.store_dir (pack JetStream storage is ephemeral)", label))
	}

	var refErr error
	visitStrings(reflect.ValueOf(&cfg.Protocols).Elem(), func(field string, s *string) {
		if refErr != nil || *s == "" {
			return
		}
		switch field {
		case "OpenAPI", "AsyncAPI", "Proto":
			// Must be bundled; configgen resolves it against the pack dir.
			if !validPackPath(*s) {
				refErr = fmt.Errorf("pack %s: %q must be a relative path inside the pack", label, *s)
			}
		case "CertFile", "KeyFile":
			abs, err := bundledFile(p, *s)
			if err != nil {
				refErr = fmt.Errorf("pack %s: tls %s: %w", label, field, err)
				return
			}
			*s = abs
		}
	})
	if refErr != nil {
		return nil, nil, refErr
	}

	genWarnings, err := configgen.Resolve(cfg, p.Dir)
	for _, w := range genWarnings {
		warnings = append(warnings, fmt.Sprintf("pack %s: %s", label, w))
	}
	if err != nil {
		return nil, nil, fmt.Errorf("pack %s: %w", label, err)
	}

	if h := cfg.Protocols.HTTP; h != nil {
		declared := map[string]bool{}
		for _, l := range h.Listeners {
			declared[l.Name] = true
		}
		for _, m := range h.Mocks {
			if m.Listener != "" && !declared[m.Listener] {
				return nil, nil, fmt.Errorf("pack %s: http mock %q names listener %q, which the pack does not declare under protocols.http.listeners",
					label, m.ID, m.Listener)
			}
		}
	}
	if errs := config.Validate(cfg); len(errs) > 0 {
		msg := fmt.Sprintf("pack %s is not a valid mockly config (%d validation error(s)):", label, len(errs))
		for _, e := range errs {
			msg += "\n  - " + e.Error()
		}
		return nil, nil, errors.New(msg)
	}
	return cfg, warnings, nil
}

// checkFootprint requires the footprint a pack's manifest declares to be the
// footprint of the config the pack really contains (computed by the function
// Build uses, on the config as a consumer loads it). The conflict pre-check
// runs on the manifest's footprint before anything is downloaded; a manifest
// that understates it would defer a port clash to a bind error at startup, or
// slip a protocol past the check altogether.
func checkFootprint(m *Manifest, cfg *config.Config, label string) error {
	actual := ComputeFootprint(cfg)
	if sameFootprint(m.Footprint, actual) {
		return nil
	}
	return fmt.Errorf("pack %s: its manifest.json declares a footprint that is not the one its mock config has (declared %s, actual %s); "+
		"the port pre-check relies on the manifest, so the pack is refused — it was not built by this version's `mockly pack`, or was altered afterwards",
		label, footprintString(m.Footprint), footprintString(actual))
}

// footprintString renders a footprint compactly, for error messages.
func footprintString(fp Footprint) string {
	var parts []string
	for _, protocol := range sortedProtocols(fp) {
		var ports []string
		for _, ep := range fp[protocol] {
			s := fmt.Sprint(ep.Port)
			if n := len(ep.Paths) + len(ep.Services); n > 0 {
				s += fmt.Sprintf(" (%d path(s))", n)
			}
			ports = append(ports, s)
		}
		parts = append(parts, protocol+" on "+strings.Join(ports, ", "))
	}
	if len(parts) == 0 {
		return "nothing"
	}
	return strings.Join(parts, "; ")
}

// CheckLoadable verifies that the pack tarball at tarballPath will load for
// the people who install it: it is extracted into a temporary directory and
// put through exactly what `mockly start` does with a cached pack — the
// sandboxed LoadPackConfig (no environment variables, no files but the
// bundled ones), validation, and the footprint cross-check. Build runs it on
// everything it produces; a registry client should run it on a tarball it
// did not just build before uploading it, because a published version is
// immutable and a pack nobody can load burns its tag.
//
// The returned warnings are LoadPackConfig's (settings a consumer's Mockly
// will ignore).
func CheckLoadable(tarballPath string) (warnings []string, err error) {
	tmp, err := os.MkdirTemp("", "mockly-pack-check-")
	if err != nil {
		return nil, fmt.Errorf("pack: %w", err)
	}
	defer os.RemoveAll(tmp) //nolint:errcheck // best effort
	dir := filepath.Join(tmp, cacheContentDirName)
	info, err := extractArchiveFile(tarballPath, dir)
	if err != nil {
		return nil, err
	}
	label := info.Manifest.Name + ":" + info.Manifest.Tag
	cfg, warnings, err := LoadPackConfig(&CachedPack{Dir: dir, Manifest: info.Manifest}, label)
	if err == nil {
		err = checkFootprint(info.Manifest, cfg, label)
	}
	if err != nil {
		return nil, notLoadableError(err)
	}
	return warnings, nil
}

// notLoadableError wraps a consumer-side load failure for the pack's author.
func notLoadableError(err error) error {
	return fmt.Errorf("pack: this pack would fail to load for consumers: %w\n"+
		"(a pack is loaded from its bundled files alone: every file the config references must be the entrypoint or listed under include: in %s, "+
		"and \"${VAR}\" is only filled from the config's own vars: map or a \"${VAR:-default}\" — never from the environment)", err, PackFileName)
}

// bundledFile resolves a pack-relative file reference to an absolute path,
// requiring it to exist inside the pack. A TLS cert/key that doesn't exist
// would otherwise be generated and written there — into the immutable cache.
func bundledFile(p *CachedPack, rel string) (string, error) {
	if !validPackPath(rel) {
		return "", fmt.Errorf("%q must be a relative path inside the pack", rel)
	}
	abs := filepath.Join(p.Dir, filepath.FromSlash(rel))
	if fi, err := os.Stat(abs); err != nil || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%q is not bundled in the pack (add it to pack.yaml include:)", rel)
	}
	return abs, nil
}

// visitStrings calls fn for every settable string struct field reachable
// from v (through pointers, structs and slices), with the field's Go name.
func visitStrings(v reflect.Value, fn func(field string, s *string)) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			visitStrings(v.Elem(), fn)
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			visitStrings(v.Index(i), fn)
		}
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < t.NumField(); i++ {
			f := v.Field(i)
			if !t.Field(i).IsExported() {
				continue
			}
			if f.Kind() == reflect.String {
				fn(t.Field(i).Name, f.Addr().Interface().(*string))
				continue
			}
			visitStrings(f, fn)
		}
	}
}
