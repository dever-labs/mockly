package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/getkin/kin-openapi/openapi3"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/configgen"
	"github.com/dever-labs/mockly/internal/pack"
)

// kin-openapi reads every spec through a cache that lives as long as the
// process and is keyed by the spec's absolute path ("suitable for
// short-lived processes", its documentation says). `mockly start --watch`
// is not one: with the config given by absolute path, a reload after an
// edit to the openapi: spec was reported as "Config reloaded" and served
// the spec as it was first read. So the default reader is replaced, before
// anything can use it, by the same one without the cache; the loader's
// refusal of external $refs does not depend on it.
func init() {
	openapi3.DefaultReadFromURI = openapi3.ReadFromURIs(openapi3.ReadFromHTTP(http.DefaultClient), openapi3.ReadFromFile)
}

// reloadConfig loads and validates the config at path, exactly like the
// start command's initial load, so --watch reloads use the same rules
// (inline schema refs resolved, defaults applied, validated) as startup.
// It never applies a reload that fails: the caller keeps serving the
// previously loaded config.
//
// Packs are re-merged from the lock and the local cache only (offline): a
// running instance never resolves or fetches packs, and never writes the
// lock. A pack added to packs: while running is reported as needing a
// restart. When the instance was started with --frozen-lockfile (frozen),
// every reload is held to the same standard as the start was: the lock must
// still cover packs: exactly, and each cached pack is re-verified against
// the digests it pins.
//
// The result owns the files its packs are loaded from (see loadedConfig) and
// must be closed once nothing reads them; on an error there is nothing to
// close.
func reloadConfig(path string, frozen bool) (*loadedConfig, error) {
	opts := pack.InstallOptions{Offline: true}
	if frozen {
		opts.Mode = pack.ModeFrozen
	}
	proj, err := loadEffectiveProject(context.Background(), path, opts)
	if err != nil {
		return nil, err
	}
	if errs := config.Validate(proj.cfg); len(errs) > 0 {
		proj.Close() //nolint:errcheck,gosec // already failing
		msg := fmt.Sprintf("%d validation error(s)", len(errs))
		for _, e := range errs {
			msg += "\n  - " + e.Error()
		}
		return nil, fmt.Errorf("%s", msg)
	}
	printConfigWarnings(proj.cfg)
	return &loadedConfig{Config: proj.cfg, proj: proj}, nil
}

// loadedConfig is an effective config together with what owns the pack
// files it names. Under --frozen-lockfile those are private snapshots
// (pack.ModeFrozen) that exist only while the config's project is open, and
// a running instance reads some of them for as long as it serves the config
// — every HTTP body.file and body.dir of a pack mock is read per request.
// So a config is closed only when nothing serves it any more: at shutdown,
// after the servers have stopped, or a while after a reload replaced it
// (see servedConfigs).
type loadedConfig struct {
	*config.Config
	proj *packProject // nil for a config that was not loaded from a project
}

// Close gives up the config's pack files. Safe on nil and more than once.
func (l *loadedConfig) Close() error {
	if l == nil {
		return nil
	}
	return l.proj.Close()
}

// reloadGrace is how long the files of a config a reload replaced are kept
// after the swap: a request that matched one of its mocks just before has
// that long to read the mock's body file (bodies are read right after the
// match, before any delay). A variable so tests can shorten it.
var reloadGrace = time.Minute

// retiredCloseHook, if set, is called by a grace timer that has taken a
// replaced config and is about to close it. Tests use it to hold the close.
var retiredCloseHook func()

// servedConfigs owns the configs an instance serves: the current one, and
// those a reload replaced, each until reloadGrace after it was replaced.
type servedConfigs struct {
	mu       sync.Mutex
	current  *loadedConfig
	retiring map[*loadedConfig]*time.Timer
	closed   bool
	// closing counts the replaced configs a grace timer has taken out of
	// retiring and is closing: closeAll waits for them.
	closing sync.WaitGroup
}

func newServedConfigs(current *loadedConfig) *servedConfigs {
	return &servedConfigs{current: current, retiring: map[*loadedConfig]*time.Timer{}}
}

// swap makes next the current config (it has just been applied to the
// servers) and closes the one it replaces after reloadGrace.
func (s *servedConfigs) swap(next *loadedConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		next.Close() //nolint:errcheck,gosec // shutting down: nothing serves it
		return
	}
	old := s.current
	s.current = next
	if old == nil || old == next {
		return
	}
	s.retiring[old] = time.AfterFunc(reloadGrace, func() {
		s.mu.Lock()
		_, still := s.retiring[old]
		delete(s.retiring, old)
		if still {
			s.closing.Add(1)
		}
		s.mu.Unlock()
		if still {
			defer s.closing.Done()
			if retiredCloseHook != nil {
				retiredCloseHook()
			}
			if err := old.Close(); err != nil {
				fmt.Fprintf(os.Stderr, "warn: removing the pack snapshots of a replaced config: %v\n", err)
			}
		}
	})
}

// closeAll closes every config, the current one included, and returns once
// a close a grace timer had already started is over too. For when the
// servers have stopped; later swaps close what they are given.
func (s *servedConfigs) closeAll() error {
	defer s.closing.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	err := s.current.Close()
	for old, timer := range s.retiring {
		timer.Stop()
		if cerr := old.Close(); err == nil {
			err = cerr
		}
		delete(s.retiring, old)
	}
	return err
}

// listening lists what a config makes Mockly listen on: every enabled
// protocol's port, and each HTTP listener by name. A reload can only swap
// mocks on servers that are already running, so a config that listens on
// anything else cannot be applied without a restart.
func listening(cfg *config.Config) []string {
	var out []string
	for protocol, endpoints := range pack.ComputeFootprint(cfg) {
		if protocol == "http" {
			continue
		}
		for _, ep := range endpoints {
			out = append(out, fmt.Sprintf("%s on :%d", protocol, ep.Port))
		}
	}
	if h := cfg.Protocols.HTTP; h != nil && h.Enabled {
		out = append(out, fmt.Sprintf("http on :%d", h.Port))
		for _, l := range h.Listeners {
			out = append(out, fmt.Sprintf("http listener %q on :%d", l.Name, l.Port))
		}
	}
	sort.Strings(out)
	return out
}

// appliedByReload reports whether the setting at path (yaml names, as in
// "protocols.http.mocks") is one a reload applies — the lists the reloaders
// in runServers hand to SetMocks/SetRules/SetMailboxes/SetFiles/SetTraps —
// or one that only says where such a list comes from (an inline schema
// reference, resolved into mocks at load).
func appliedByReload(path string) bool {
	switch path {
	case "protocols.smtp.rules", "protocols.imap.mailboxes", "protocols.ftp.files",
		"protocols.snmp.traps", "protocols.grpc.services", "protocols.http.openapi":
		return true
	}
	parts := strings.Split(path, ".")
	return len(parts) == 3 && parts[0] == "protocols" && (parts[2] == "mocks" || parts[2] == "asyncapi")
}

// serverSettings flattens everything in cfg that Mockly reads only when it
// starts — and so a reload cannot apply — into "yaml.path" -> value: the
// whole mockly: section (management API/UI ports, TLS, CORS, metrics), the
// scenarios, and every setting of every enabled protocol that is not one of
// its reloadable lists (TLS, FTP passive ports, HTTP listeners, a GraphQL
// path, SNMP users, AMQP topology, ...). Found by reflection, so a setting
// added to a protocol is covered without a change here.
//
// A path into a pack's private snapshot (--frozen-lockfile: a TLS cert/key
// rewritten to its absolute path in the pack) is recorded by the pack
// content it names rather than by where that copy happens to be, since
// every load makes a new copy: see settingValue.
func serverSettings(cfg *config.Config) map[string]string {
	out := map[string]string{}
	flattenSettings(out, "mockly", reflect.ValueOf(cfg.Mockly))
	if len(cfg.Scenarios) > 0 {
		out["scenarios"] = settingValue(reflect.ValueOf(cfg.Scenarios))
	}
	protocols := reflect.ValueOf(cfg.Protocols)
	for i := 0; i < protocols.NumField(); i++ {
		// A protocol that is off has no settings in use; turning one on or
		// off is a change to what Mockly listens on (see listening).
		p := protocols.Field(i)
		if p.IsNil() {
			continue
		}
		if on := p.Elem().FieldByName("Enabled"); on.IsValid() && !on.Bool() {
			continue
		}
		flattenSettings(out, "protocols."+yamlName(protocols.Type().Field(i)), p.Elem())
	}
	// Whose servers they are. A reload hands a running server new entries;
	// it must be the same source's server, or one source's entries would be
	// served with the settings another started the server with: the packs
	// that declared a protocol's server, and the servers packs run on ports
	// of their own, block by block.
	// What each pack is allowed to do (allow:). Capabilities are local
	// policy, not pinned content — mockly.lock does not record them, and
	// changing them is no drift — but a running instance must not gain
	// (or lose) them behind its back: granted when it started, until it
	// restarts.
	for _, p := range cfg.Packs {
		if len(p.Allow) == 0 {
			continue
		}
		key := p.Ref
		if ref, err := pack.ParseReference(p.Ref); err == nil {
			key = ref.RepositoryRef()
		}
		allow := slices.Clone(p.Allow)
		slices.Sort(allow)
		out["packs["+key+"].allow"] = settingValue(reflect.ValueOf(slices.Compact(allow)))
	}
	for proto, source := range cfg.PackProtocols {
		out["protocols."+proto+" (declared by pack)"] = source
	}
	for _, own := range cfg.PackServers {
		blocks := reflect.ValueOf(own.Protocols)
		for i := 0; i < blocks.NumField(); i++ {
			if b := blocks.Field(i); !b.IsNil() {
				name := yamlName(blocks.Type().Field(i))
				out["pack "+own.Source+" (own server): protocols."+name] = settingValue(reflect.ValueOf(packServerSettings(name, b.Elem())))
			}
		}
	}
	return out
}

// packServerSettings is the settings of a pack's own server as one value:
// flattenSettings of its block, which leaves out the reloadable lists.
func packServerSettings(name string, block reflect.Value) map[string]string {
	out := map[string]string{}
	flattenSettings(out, "protocols."+name, block)
	return out
}

func yamlName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
	if name == "" || name == "-" {
		return strings.ToLower(f.Name)
	}
	return name
}

// flattenSettings records v under path: field by field for a struct (a nil
// pointer to one counts as its zero value, so "tls:" left out and
// "tls: {enabled: false}" are the same setting), entry by entry for a list
// of named things (HTTP listeners), and as one value otherwise.
func flattenSettings(out map[string]string, path string, v reflect.Value) {
	if appliedByReload(path) {
		return
	}
	if v.Kind() == reflect.Pointer && v.Type().Elem().Kind() == reflect.Struct {
		if v.IsNil() {
			v = reflect.Zero(v.Type().Elem())
		} else {
			v = v.Elem()
		}
	}
	switch {
	case v.Kind() == reflect.Struct && !v.Type().Implements(jsonMarshaler) && !reflect.PointerTo(v.Type()).Implements(jsonMarshaler):
		for i := 0; i < v.NumField(); i++ {
			if f := v.Type().Field(i); f.IsExported() {
				flattenSettings(out, path+"."+yamlName(f), v.Field(i))
			}
		}
	case v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Struct && v.Type().Elem().NumField() > 0 && v.Type().Elem().Field(0).Name == "Name":
		for i := 0; i < v.Len(); i++ {
			flattenSettings(out, fmt.Sprintf("%s[%s]", path, v.Index(i).Field(0)), v.Index(i))
		}
	default:
		out[path] = settingValue(v)
	}
}

var jsonMarshaler = reflect.TypeFor[json.Marshaler]()

// snapshotPath matches, in a JSON-encoded setting, the directory of a
// pack's private snapshot (<snapshots>/<id>/<n>-<sha256>/content, see
// pack.SnapshotsRoot), capturing the sha256 of the pack's tarball. nil if
// the cache root can't be found. Compiled once per cache root.
func snapshotPath() *regexp.Regexp {
	root, err := pack.SnapshotsRoot()
	if err != nil {
		return nil
	}
	snapshotPathCache.mu.Lock()
	defer snapshotPathCache.mu.Unlock()
	if snapshotPathCache.root == root && snapshotPathCache.re != nil {
		return snapshotPathCache.re
	}
	quoted, err := json.Marshal(filepath.Clean(root))
	if err != nil {
		return nil
	}
	sep := regexp.QuoteMeta(strings.Trim(string(mustJSON(string(filepath.Separator))), `"`))
	re := regexp.MustCompile(regexp.QuoteMeta(strings.Trim(string(quoted), `"`)) + sep + `[0-9a-f]+` + sep + `[0-9]+-([0-9a-f]{64})` + sep + `content`)
	snapshotPathCache.root, snapshotPathCache.re = root, re
	return re
}

var snapshotPathCache struct {
	mu   sync.Mutex
	root string
	re   *regexp.Regexp
}

func mustJSON(v any) []byte {
	data, _ := json.Marshal(v)
	return data
}

// settingValue is v JSON-encoded, with every path into a pack's private
// snapshot replaced by the pack content it names (see snapshotPath). The
// replacement is made here, on the one encoding of the value itself, and
// never on a value that holds other settings already encoded (the settings
// of a pack's own server are one value: see packServerSettings): there a
// path is encoded twice — its escapes escaped again — and no longer
// matches.
func settingValue(v reflect.Value) string {
	data, err := json.Marshal(v.Interface())
	if err != nil {
		return fmt.Sprintf("%#v", v.Interface())
	}
	if re := snapshotPath(); re != nil {
		return re.ReplaceAllString(string(data), "<pack snapshot sha256:$1>")
	}
	return string(data)
}

// startedWith is what a running instance was started with, as far as a
// reload cannot change it. It is taken once, when the watcher starts, so
// nothing that happens to the running config afterwards can make every
// later reload look like a change.
type startedWith struct {
	listening []string
	settings  map[string]string
}

func startedWithConfig(cfg *config.Config) startedWith {
	return startedWith{listening: listening(cfg), settings: serverSettings(cfg)}
}

// restartNeeded reports why reloaded can't be applied to an instance that
// is serving running — "" if it can.
func restartNeeded(running, reloaded *config.Config) string {
	return startedWithConfig(running).restartNeeded(reloaded)
}

// restartNeeded reports why reloaded can't be applied to the instance — ""
// if it can. A reload hands each running server its new mocks and nothing
// else, so a config that listens somewhere else, or differs in any other
// setting, would be reported as reloaded without being in effect.
func (was startedWith) restartNeeded(reloaded *config.Config) string {
	now := startedWithConfig(reloaded)
	diff := func(a, b []string) []string {
		in := map[string]bool{}
		for _, s := range b {
			in[s] = true
		}
		var out []string
		for _, s := range a {
			if !in[s] {
				out = append(out, s)
			}
		}
		return out
	}
	var parts []string
	if gone := diff(was.listening, now.listening); len(gone) > 0 {
		parts = append(parts, "no longer used: "+strings.Join(gone, ", "))
	}
	if added := diff(now.listening, was.listening); len(added) > 0 {
		parts = append(parts, "new: "+strings.Join(added, ", "))
	}
	if len(parts) > 0 {
		return "it changes what Mockly listens on (" + strings.Join(parts, "; ") + ")"
	}

	var changed []string
	for path, v := range was.settings {
		if now.settings[path] != v {
			changed = append(changed, path)
		}
	}
	for path := range now.settings {
		if _, ok := was.settings[path]; !ok {
			changed = append(changed, path)
		}
	}
	if len(changed) > 0 {
		sort.Strings(changed)
		return "it changes settings that are only read at startup (changed: " + strings.Join(changed, ", ") + ")"
	}
	return ""
}

// watchState is what the watcher knows about the files the effective config
// at cfgPath is loaded from, as of the last time it looked.
type watchState struct {
	// main is the main config file (directory mode resolved).
	main string
	// The files, as absolute paths. content: the YAML files (main config,
	// directory-mode siblings, includes), mockly.lock when packs are
	// declared, and the specs behind openapi:/asyncapi:/proto: references
	// (with a .proto's local imports) — a reload reads them all. bodyFiles
	// and bodyDirs: what HTTP mocks reference with body.file and body.dir.
	content, bodyFiles, bodyDirs []string
	// direct holds the content files and what they resolve to through
	// symlinks: an event naming one of them always means a reload.
	direct map[string]bool
	// fingerprint tells whether a reload is due when an event names
	// anything else. A content file: what it resolves to and a hash of its
	// content. A body file: what it resolves to — it only has to exist, its
	// content is read on every request. A body dir: the files in it — each
	// is a mock.
	fingerprint map[string]string
	// dirs are the directories to watch for all of the above.
	dirs map[string]bool
}

const missing = "missing"

func absClean(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// resolveWatch works out the watchState of the config at cfgPath. prev is
// the state before (nil the first time): while the config does not load,
// the files it was last known to be loaded from stay watched — the fix may
// be made in any of them.
func resolveWatch(cfgPath string, prev *watchState) (*watchState, error) {
	st := &watchState{direct: map[string]bool{}, fingerprint: map[string]string{}, dirs: map[string]bool{}}

	cfg, src, loadErr := config.LoadWithSources(cfgPath)
	yamls := src.Files
	if loadErr != nil {
		// The load stopped at the first file it could not read; includes
		// after that one are still to be watched.
		if all, err := config.ResolvedFiles(cfgPath); err == nil {
			yamls = append(yamls, all...)
		}
	}
	switch {
	case len(yamls) > 0:
		st.main = absClean(yamls[0])
	case prev != nil:
		st.main = prev.main
	default:
		return nil, loadErr
	}
	st.content, st.bodyFiles, st.bodyDirs = yamls, src.BodyFiles, src.BodyDirs
	if loadErr == nil {
		// Relative to the main config's directory, like the load.
		st.content = append(st.content, configgen.SpecFiles(cfg, filepath.Dir(st.main))...)
	} else if prev != nil {
		st.content = append(st.content, prev.content...)
		st.bodyFiles = append(st.bodyFiles, prev.bodyFiles...)
		st.bodyDirs = append(st.bodyDirs, prev.bodyDirs...)
	}
	// Only a config with packs: reads the lock. If the config can't be
	// loaded right now, watch the lock anyway.
	if loadErr != nil || len(cfg.Packs) > 0 {
		st.content = append(st.content, filepath.Join(filepath.Dir(st.main), pack.LockFileName))
	}

	unique := func(paths []string) []string {
		seen := map[string]bool{}
		var out []string
		for _, p := range paths {
			if p = absClean(p); !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
		return out
	}
	st.content, st.bodyFiles, st.bodyDirs = unique(st.content), unique(st.bodyFiles), unique(st.bodyDirs)

	for _, f := range st.content {
		st.direct[f] = true
		st.dirs[filepath.Dir(f)] = true
		target, err := filepath.EvalSymlinks(f)
		if err != nil {
			st.fingerprint["file "+f] = missing
			continue
		}
		// A symlinked file can also be edited in place, where it really is.
		st.direct[target] = true
		st.dirs[filepath.Dir(target)] = true
		sum := "unreadable"
		if data, err := os.ReadFile(target); err == nil { // #nosec G304 -- a file the user's own config is loaded from
			sum = fmt.Sprintf("%x", sha256.Sum256(data))
		}
		st.fingerprint["file "+f] = target + " " + sum
	}
	for _, f := range st.bodyFiles {
		st.dirs[filepath.Dir(f)] = true
		target, err := filepath.EvalSymlinks(f)
		if err != nil {
			target = missing
		}
		st.fingerprint["body.file "+f] = target
	}
	for _, d := range st.bodyDirs {
		st.dirs[filepath.Dir(d)] = true
		st.fingerprint["body.dir "+d] = st.listBodyDir(d)
	}
	return st, nil
}

// listBodyDir lists the files under a body.dir directory the way the load
// walks it (nothing whose name starts with a dot), and adds every directory
// it walks to the directories to watch.
func (st *watchState) listBodyDir(root string) string {
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != root && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			st.dirs[p] = true
		} else {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return missing
	}
	return strings.Join(files, "\n")
}

// watchConfig watches every file the effective config at cfgPath is loaded
// from and calls apply with the freshly reloaded config each time one of
// them changes, until ctx is done: the main file, directory-mode
// auto-included siblings, explicit Include globs, mockly.lock when packs
// are declared, the specs that openapi:/asyncapi:/proto: point to, and the
// files and directories of body.file/body.dir (see watchState). running is
// the config the instance was started with; frozen whether it was started
// with --frozen-lockfile (see reloadConfig).
//
// It runs entirely on the calling goroutine — events, the debounce timer,
// reloads and apply — so once it has returned, nothing it started is still
// running, printing, or about to call apply: a caller that needs to wait
// for the watcher to stop waits for watchConfig to return.
//
// Scope: a reload only updates mocks on already-running protocol servers
// (the same SetMocks/SetRules/SetMailboxes/SetFiles code path the
// management API's bulk-set endpoints use). A reloaded config that would
// listen on a different set of ports — a protocol enabled or disabled, a
// port changed, a pack with its own HTTP listener added or removed — or
// that differs in any other setting read only at startup (TLS, the
// management API/UI, FTP passive ports, scenarios, ...; see serverSettings)
// is not applied at all: it needs a restart, and saying so beats reporting
// a reload that is not in effect. Reload failures (a missing config file,
// invalid YAML, failed validation) are logged to stderr too; in every such
// case the previous config keeps serving.
//
// fsnotify watches directories rather than individual files so edits made
// via an atomic rename (as many editors/tools do) are still seen. An event
// that names one of the watched files (or what it resolves to through
// symlinks) means a reload. An event for anything else in those
// directories is never a reload by itself, whatever the name: when
// something was created, renamed or removed — a symlink swapped the way
// Kubernetes updates a mounted ConfigMap, a new file that an include glob
// or a body.dir now covers — the watched files are looked at again, and
// the config is reloaded only if they are now other files, or files with
// other content, than at the last look. Plain writes to other files
// (another program's output, an editor's or a lock's temp file) are
// ignored. Rapid bursts of events (common with editor saves) are debounced.
//
// apply is handed every reloaded config it is to serve, and owns it from
// then on: it must Close it once nothing reads its pack files (see
// loadedConfig and servedConfigs). A reloaded config that is not applied is
// closed here.
func watchConfig(ctx context.Context, cfgPath string, running *config.Config, frozen bool, apply func(*loadedConfig)) error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("starting config watcher: %w", err)
	}
	defer func() { _ = watcher.Close() }()
	started := startedWithConfig(running)

	// A directory that can't be watched (it does not exist yet) is reported
	// once, not at every look.
	warned := map[string]bool{}
	watchDirs := func(st *watchState) {
		watching := map[string]bool{}
		for _, dir := range watcher.WatchList() {
			watching[dir] = true
		}
		for dir := range st.dirs {
			if watching[dir] {
				continue
			}
			if err := watcher.Add(dir); err != nil {
				if !warned[dir] {
					fmt.Fprintf(os.Stderr, "warn: watch %q: %v\n", dir, err)
					warned[dir] = true
				}
				continue
			}
			delete(warned, dir)
		}
	}

	state, err := resolveWatch(cfgPath, nil)
	if err != nil {
		return fmt.Errorf("resolving files to watch: %w", err)
	}
	watchDirs(state)
	fmt.Printf("→ Watching config   %s (%d file(s))\n", cfgPath, len(state.content)+len(state.bodyFiles))

	// reload looks at the watched files again — an include glob may match a
	// file that was just created, a symlink may point somewhere else — and
	// reloads the config if force is set or anything about them changed.
	reload := func(force bool) {
		if now, err := resolveWatch(cfgPath, state); err == nil {
			force = force || !maps.Equal(now.fingerprint, state.fingerprint)
			state = now
			watchDirs(state)
		}
		if !force {
			return
		}
		if _, err := os.Stat(state.main); errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "error: config file %s is missing; keeping previous config\n", state.main)
			return
		}
		cfg, err := reloadConfig(cfgPath, frozen)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: config reload failed, keeping previous config: %v\n", err)
			return
		}
		if why := started.restartNeeded(cfg.Config); why != "" {
			cfg.Close() //nolint:errcheck,gosec // never served
			fmt.Fprintf(os.Stderr, "error: config reload not applied, keeping previous config: the change needs a restart, because %s\n", why)
			return
		}
		apply(cfg)
		fmt.Println("→ Config reloaded")
	}

	// One timer, owned by this loop. An event for a watched file restarts
	// it (the debounce); any other event only starts it if it isn't
	// running, so a directory that never goes quiet can't hold off a look.
	const debounce = 200 * time.Millisecond
	var (
		timer   *time.Timer
		expired <-chan time.Time
		force   bool
	)
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-expired:
			f := force
			timer, expired, force = nil, nil, false
			reload(f)
		case event, ok := <-watcher.Events:
			if !ok {
				return nil
			}
			direct := state.direct[absClean(event.Name)]
			switch {
			case direct && event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove) != 0:
				force = true
			case !direct && event.Op&(fsnotify.Create|fsnotify.Rename|fsnotify.Remove) != 0:
				if timer != nil {
					continue // a look is already on its way
				}
			default:
				continue
			}
			if timer != nil {
				timer.Stop()
			}
			timer = time.NewTimer(debounce)
			expired = timer.C
		case err, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			fmt.Fprintf(os.Stderr, "warn: config watcher error: %v\n", err)
		}
	}
}
