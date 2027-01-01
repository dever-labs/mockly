package pack

import (
	"errors"
	"fmt"
	"os"
	"path"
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
//     cert/key) must be a file bundled in the pack, named relative to the
//     entrypoint's directory — never an absolute path, one that climbs out
//     of the pack, or one through a symlink (see packFile; HTTP body files
//     are already confined to the directory of the file naming them by the
//     loader);
//   - settings that write to the user's disk are dropped: HTTP record mode
//     and a NATS JetStream store_dir;
//   - a pack can't declare packs: of its own (no transitive packs);
//   - a key of its config files that this Mockly does not know is a
//     warning (the pack may come from a newer Mockly);
//   - it must be a valid config in its own right (config.ValidateStructure;
//     a value config.ValidateValues rejects is only a warning), and its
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
	// Warned about, not refused: a pack built by a newer Mockly may use a
	// setting this one does not know yet. `mockly pack` refuses them (see
	// Build), so it is never a pack's own typo.
	for _, k := range cfg.UnknownKeys() {
		if rel, err := filepath.Rel(p.Dir, k.File); err == nil {
			k.File = filepath.ToSlash(rel)
		}
		warnings = append(warnings, fmt.Sprintf("pack %s: %s", label, k))
	}
	if h := cfg.Protocols.HTTP; h != nil && h.Record != nil {
		if h.Record.Enabled {
			warnings = append(warnings, fmt.Sprintf("pack %s: ignoring http.record (a pack can't enable record mode)", label))
		}
		h.Record = nil // also when disabled: nothing of it is a pack's to set
	}
	if n := cfg.Protocols.NATS; n != nil && n.JetStream != nil && n.JetStream.StoreDir != "" {
		n.JetStream.StoreDir = ""
		warnings = append(warnings, fmt.Sprintf("pack %s: ignoring nats.jetstream.store_dir (pack JetStream storage is ephemeral)", label))
	}

	// Every file reference is relative to the entrypoint's directory, as it
	// is for the same config run with `mockly start -c` (see packFile).
	var refErr error
	visitStrings(reflect.ValueOf(&cfg.Protocols).Elem(), func(field string, s *string) {
		if refErr != nil || *s == "" {
			return
		}
		switch field {
		case "OpenAPI", "AsyncAPI", "Proto":
			// Left as written: configgen resolves it against the same
			// directory packFile does.
			if _, err := packFile(p, *s); err != nil {
				refErr = fmt.Errorf("pack %s: %s: %w", label, strings.ToLower(field), err)
			}
		case "CertFile", "KeyFile":
			abs, err := packFile(p, *s)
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

	genWarnings, err := configgen.Resolve(cfg, filepath.Dir(p.EntrypointPath()))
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
	// A value a server does not implement (an enum typo) is a warning in a
	// pack, as an unknown key is: the person using the pack can't fix it.
	// `mockly pack` refuses both (see Build).
	for _, err := range config.ValidateValues(cfg) {
		warnings = append(warnings, fmt.Sprintf("pack %s: %v", label, err))
	}
	if errs := config.ValidateStructure(cfg); len(errs) > 0 {
		msg := fmt.Sprintf("pack %s is not a valid mockly config (%d validation error(s)):", label, len(errs))
		for _, e := range errs {
			msg += "\n  - " + e.Error()
		}
		return nil, nil, errors.New(msg)
	}
	if err := checkPackRules(cfg, label); err != nil {
		return nil, nil, err
	}
	return cfg, warnings, nil
}

// checkFootprint requires a pack's manifest to declare everything the config
// the pack really contains binds. The conflict pre-check runs on the
// manifest's footprint before anything is downloaded; a manifest that
// understates it would defer a port clash to a bind error at startup, or slip
// a protocol past the check altogether. See compareFootprints for exactly
// what is compared — not the output of ComputeFootprint as a whole, so that a
// pack is not tied to the version of Mockly that built it.
//
// A manifest that declares more than the config binds is accepted, with a
// warning: the pre-check then only reserves too much for the pack.
func checkFootprint(m *Manifest, cfg *config.Config, label string) (warnings []string, err error) {
	actual := ComputeFootprint(cfg)
	missing, extra := compareFootprints(m.Footprint, actual)
	if len(missing) > 0 {
		return nil, fmt.Errorf("pack %s: its manifest.json does not declare everything its mock config binds: %s (declared %s, actual %s); "+
			"the port pre-check relies on the manifest, so the pack is refused — it was not built by `mockly pack`, or was altered afterwards",
			label, strings.Join(missing, "; "), footprintString(m.Footprint), footprintString(actual))
	}
	if len(extra) > 0 {
		warnings = append(warnings, fmt.Sprintf("pack %s: its manifest.json declares %s, which its mock config does not bind; the port pre-check reserves it for the pack all the same",
			label, strings.Join(extra, "; ")))
	}
	return warnings, nil
}

// footprintString renders what a footprint binds compactly, for error
// messages.
func footprintString(fp Footprint) string {
	var parts []string
	for _, protocol := range sortedProtocols(fp) {
		b := bindingsOf(protocol, fp[protocol])
		if len(b.ports) == 0 {
			continue
		}
		ports := make([]string, len(b.ports))
		for i, port := range b.ports {
			ports[i] = fmt.Sprint(port)
			if path, ok := b.graphQLPaths[port]; ok {
				ports[i] += " at " + path
			}
		}
		s := protocol + " on " + strings.Join(ports, ", ")
		for _, r := range b.passive {
			s += fmt.Sprintf(" (passive ports %d-%d)", r.From, r.To)
		}
		parts = append(parts, s)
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
// will ignore) and checkFootprint's (a manifest declaring more than the pack
// binds).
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
		var fw []string
		fw, err = checkFootprint(info.Manifest, cfg, label)
		warnings = append(warnings, fw...)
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

// packFile resolves a file a pack's config references (an openapi/asyncapi/
// proto spec, a TLS cert/key) to the absolute path of a file bundled in the
// pack.
//
// The reference is relative to the directory of the pack's entrypoint — what
// the config loader does for a local config's spec references and HTTP body
// files, so a config means the same in a pack as under `mockly start -c`,
// wherever in the pack it lives. (A local config's TLS paths are relative to
// the working directory instead, which means nothing for a pack: they follow
// the same rule here.) It may use ".." to reach a file elsewhere in the pack,
// but must stay inside the pack root: an absolute path, one that climbs out
// of the pack, or one that passes through a symlink is refused.
//
// The file must exist. A TLS cert/key that doesn't would otherwise be
// generated and written there — into the immutable cache.
func packFile(p *CachedPack, ref string) (string, error) {
	if path.IsAbs(ref) || filepath.IsAbs(ref) || filepath.VolumeName(ref) != "" || strings.Contains(ref, `\`) {
		return "", fmt.Errorf("%q must be a relative path inside the pack", ref)
	}
	rel := path.Join(path.Dir(p.Manifest.Entrypoint), ref)
	if rel == ".." || strings.HasPrefix(rel, "../") || !validPackPath(rel) {
		return "", fmt.Errorf("%q must be a relative path inside the pack (it is relative to the directory of the pack's entrypoint, %s)", ref, p.Manifest.Entrypoint)
	}
	notBundled := fmt.Errorf("%q is not bundled in the pack: there is no file %s in it (a path is relative to the directory of the pack's entrypoint, %s; add the file to pack.yaml include:)",
		ref, rel, p.Manifest.Entrypoint)
	abs := p.Dir
	var fi os.FileInfo
	for _, part := range strings.Split(rel, "/") {
		abs = filepath.Join(abs, part)
		var err error
		if fi, err = os.Lstat(abs); err != nil {
			return "", notBundled
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%q passes through a symbolic link, which a pack can't contain", ref)
		}
	}
	if !fi.Mode().IsRegular() {
		return "", notBundled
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
