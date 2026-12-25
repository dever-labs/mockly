package pack_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// logged collects an Installer's notes.
type logged struct {
	mu   sync.Mutex
	msgs []string
}

func (l *logged) installer(t testing.TB) *pack.Installer {
	in := installer(t)
	in.Log = func(msg string) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.msgs = append(l.msgs, msg)
	}
	return in
}

func (l *logged) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.msgs, "\n")
}

// TestTarballChangedForLockedVersionOnColdCache is the regression test for
// the one path that printed a bare "integrity mismatch": the registry still
// serves the manifest the lock pins but different bytes as pack.tar.gz, and
// the cache is empty so the tarball has to be downloaded.
func TestTarballChangedForLockedVersionOnColdCache(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "original", 8080)
	sp := specs(reg.ref("team/api:1.0.0"))
	_, lock, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pinned := *lock.Find(reg.host + "/team/api")

	other := buildTarball(t, reg.ref("team/api:1.0.0"), "replaced")
	writeFile(t, reg.versionFile("team/api:1.0.0", pack.TarballName), string(other))

	for name, mode := range map[string]pack.Mode{"locked": pack.ModeLocked, "frozen": pack.ModeFrozen} {
		t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
		_, _, err := installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{Mode: mode})
		if err == nil {
			t.Fatalf("%s: installed a tarball the lock does not pin", name)
		}
		for _, want := range []string{reg.host + "/team/api:1.0.0", "changed on the registry", "pins pack.tar.gz " + pinned.Integrity,
			"now serves " + pack.DigestBytes(other), "delete this pack's entry from mockly.lock"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error does not mention %q: %v", name, want, err)
			}
		}
		if n := cacheEntries(t); n != 0 {
			t.Errorf("%s: cache has %d entries after a rejected tarball", name, n)
		}
	}

	// `mockly update` resolving to the version already pinned is no
	// different: the lock says what that version is.
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	_, _, err = installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeUpdate})
	if err == nil || !strings.Contains(err.Error(), "changed on the registry") || !strings.Contains(err.Error(), "pins pack.tar.gz "+pinned.Integrity) ||
		strings.Contains(err.Error(), "is not the one its own manifest.json names") {
		t.Fatalf("update to the pinned version: err = %v", err)
	}

	// With no lock there is nothing it "changed" from: the registry simply
	// contradicts itself.
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	_, _, err = installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "is not the one its own manifest.json names") || !strings.Contains(err.Error(), "integrity mismatch") ||
		strings.Contains(err.Error(), "changed on the registry") {
		t.Fatalf("no lock: err = %v", err)
	}
}

// TestManifestDigestIsCheckedBeforeParsing: with a pinned manifest digest,
// bytes that don't match it are never handed to the JSON parser.
func TestManifestDigestIsCheckedBeforeParsing(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	_, lock, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:^1.0.0")), nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, reg.versionFile("team/api:1.0.0", "manifest.json"), `{"schema_version": 1, "name": [this is not JSON`)

	for name, tc := range map[string]struct {
		sp   []pack.Spec
		opts pack.InstallOptions
	}{
		"locked, cold cache": {specs(reg.ref("team/api:^1.0.0")), pack.InstallOptions{}},
		"frozen, cold cache": {specs(reg.ref("team/api:^1.0.0")), pack.InstallOptions{Mode: pack.ModeFrozen}},
		"update":             {specs(reg.ref("team/api:^1.0.0")), pack.InstallOptions{Mode: pack.ModeUpdate}},
		"edited tag":         {specs(reg.ref("team/api:1.0.0")), pack.InstallOptions{}},
	} {
		if !strings.HasPrefix(name, "update") && !strings.HasPrefix(name, "edited") {
			t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
		}
		_, _, err := installer(t).Install(context.Background(), tc.sp, lock, tc.opts)
		if err == nil || !strings.Contains(err.Error(), "changed on the registry") || strings.Contains(err.Error(), "parsing") {
			t.Errorf("%s: err = %v, want the digest mismatch, not a parse error", name, err)
		}
	}
	// Unpinned, the same bytes are a parse error.
	_, _, err = installer(t).Install(context.Background(), specs(reg.ref("team/api:1.0.0")), nil, pack.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "parsing manifest.json") {
		t.Fatalf("no lock: err = %v", err)
	}
}

// TestLockEntryWithoutManifestIntegrity: an entry that pins only the tarball
// works the same warm and cold, and gains its manifest digest — with a note
// — the first time the manifest is fetched and verified.
func TestLockEntryWithoutManifestIntegrity(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	sp := specs(reg.ref("team/api:^1.0.0"))
	_, full, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := *full.Find(reg.host + "/team/api")
	unpinned := func() *pack.LockFile {
		e := want
		e.ManifestIntegrity = ""
		l := &pack.LockFile{Version: pack.LockVersion}
		l.Upsert(e)
		return l
	}
	const note = "had no manifest_integrity for this pack; recorded "

	t.Run("warm cache: nothing to fetch, nothing to say", func(t *testing.T) {
		var log logged
		got, lock, err := log.installer(t).Install(context.Background(), sp, unpinned(), pack.InstallOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if got[0].Entry.ManifestIntegrity != "" || lock.Find(want.Ref).ManifestIntegrity != "" || log.String() != "" {
			t.Fatalf("entry = %+v, log = %q", got[0].Entry, log.String())
		}
	})
	t.Run("cold cache: recorded", func(t *testing.T) {
		t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
		var log logged
		got, lock, err := log.installer(t).Install(context.Background(), sp, unpinned(), pack.InstallOptions{})
		if err != nil {
			t.Fatalf("cold cache with an unpinned manifest: %v", err)
		}
		if got[0].Entry != want || *lock.Find(want.Ref) != want {
			t.Fatalf("entry = %+v, want %+v", got[0].Entry, want)
		}
		if !strings.Contains(log.String(), reg.host+"/team/api:1.0.0") || !strings.Contains(log.String(), note+want.ManifestIntegrity) {
			t.Fatalf("log = %q, want a note about the recorded digest", log.String())
		}
	})
	t.Run("update: recorded", func(t *testing.T) {
		var log logged
		_, lock, err := log.installer(t).Install(context.Background(), sp, unpinned(), pack.InstallOptions{Mode: pack.ModeUpdate})
		if err != nil {
			t.Fatal(err)
		}
		if *lock.Find(want.Ref) != want || !strings.Contains(log.String(), note+want.ManifestIntegrity) {
			t.Fatalf("entry = %+v, log = %q", lock.Find(want.Ref), log.String())
		}
	})
	t.Run("frozen, cold cache: works and leaves the lock alone", func(t *testing.T) {
		t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
		var log logged
		got, lock, err := log.installer(t).Install(context.Background(), sp, unpinned(), pack.InstallOptions{Mode: pack.ModeFrozen})
		if err != nil {
			t.Fatalf("frozen, cold cache with an unpinned manifest: %v", err)
		}
		if got[0].Entry.ManifestIntegrity != "" || lock.Find(want.Ref).ManifestIntegrity != "" || log.String() != "" {
			t.Fatalf("frozen changed the lock entry: %+v (log %q)", got[0].Entry, log.String())
		}
		if !strings.Contains(entrypointBody(t, got[0].Pack), "v1") {
			t.Fatal("wrong content")
		}
	})
	t.Run("cold cache, lock not to be updated: nothing recorded", func(t *testing.T) {
		// An ad-hoc fetch of a declared pack must leave its entry exactly
		// as it is — also the manifest digest it does not have.
		t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
		var log logged
		got, lock, err := log.installer(t).Install(context.Background(), sp, unpinned(),
			pack.InstallOptions{SkipConflictCheck: true, NoLockUpdate: map[string]bool{want.Ref: true}})
		if err != nil {
			t.Fatal(err)
		}
		if got[0].Entry.ManifestIntegrity != "" || lock.Find(want.Ref).ManifestIntegrity != "" || log.String() != "" {
			t.Fatalf("entry = %+v, log = %q; want the entry untouched and nothing noted", got[0].Entry, log.String())
		}
	})
	t.Run("re-resolved to the same pin, lock not to be updated: nothing noted", func(t *testing.T) {
		// `mockly fetch <ref>` of a declared pack with another tag that
		// resolves to the pinned version: the entry is not updated, so
		// there is no digest being recorded to tell anybody about.
		var log logged
		other := specs(reg.ref("team/api:1.0.0"))
		got, lock, err := log.installer(t).Install(context.Background(), other, unpinned(),
			pack.InstallOptions{SkipConflictCheck: true, NoLockUpdate: map[string]bool{want.Ref: true}})
		if err != nil {
			t.Fatal(err)
		}
		if got[0].Entry.ResolvedTag != "1.0.0" || lock.Find(want.Ref).ManifestIntegrity != "" || log.String() != "" {
			t.Fatalf("entry = %+v, lock entry = %+v, log = %q; want the lock entry untouched and nothing noted", got[0].Entry, lock.Find(want.Ref), log.String())
		}
	})
	t.Run("still pins the tarball", func(t *testing.T) {
		// Same manifest-less entry, but the registry now serves other
		// content for the version.
		reg.republish("team/api:1.0.0", "replaced", 8080)
		for name, opts := range map[string]pack.InstallOptions{
			"update":     {Mode: pack.ModeUpdate},
			"cold cache": {},
		} {
			if name == "cold cache" {
				t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
			}
			reg.reset()
			_, _, err := installer(t).Install(context.Background(), sp, unpinned(), opts)
			if err == nil || !strings.Contains(err.Error(), "changed on the registry") || !strings.Contains(err.Error(), "pins pack.tar.gz "+want.Integrity) {
				t.Errorf("%s: err = %v, want the tarball change reported", name, err)
			}
			// The manifest already names another tarball: there is no need
			// to download it to find out.
			if n := reg.count(pack.TarballName); n != 0 {
				t.Errorf("%s: downloaded %d tarball(s) the manifest already showed to be the wrong one", name, n)
			}
		}
	})
}

// TestLockPinsTarballUnderAnotherNameOrTag covers each half of the check
// that a cached tarball really is the pack version the lock says it is.
func TestLockPinsTarballUnderAnotherNameOrTag(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	reg.publish("other/api:1.0.0", "other", 8080)
	sp := specs(reg.ref("team/api:^1.0.0"))
	_, lock, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, otherLock, err := installer(t).Install(context.Background(), specs(reg.ref("other/api:^1.0.0")), nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// Same version, same digest in the cache — but another pack's.
	renamed := *lock.Find(reg.host + "/team/api")
	renamed.Integrity = otherLock.Find(reg.host + "/other/api").Integrity
	nameLock := &pack.LockFile{Version: pack.LockVersion}
	nameLock.Upsert(renamed)
	for _, mode := range []pack.Mode{pack.ModeLocked, pack.ModeFrozen} {
		_, _, err := installer(t).Install(context.Background(), sp, nameLock, pack.InstallOptions{Mode: mode})
		if err == nil || !strings.Contains(err.Error(), "team/api:1.0.0 to "+renamed.Integrity+", but that tarball is other/api:1.0.0") {
			t.Fatalf("mode %d: err = %v, want the name mismatch", mode, err)
		}
	}

	e := *lock.Find(reg.host + "/team/api")
	e.ResolvedTag = "1.5.0" // same pack name, same digest, another version
	lock.Upsert(e)
	for _, mode := range []pack.Mode{pack.ModeLocked, pack.ModeFrozen} {
		_, _, err := installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{Mode: mode})
		if err == nil || !strings.Contains(err.Error(), "team/api:1.5.0 to "+e.Integrity+", but that tarball is team/api:1.0.0") {
			t.Fatalf("mode %d: err = %v, want the tag mismatch", mode, err)
		}
	}
}

// editServedManifest rewrites one field of the manifest.json a registry
// serves, leaving the tarball alone.
func (r *testRegistry) editServedManifest(nameTag string, edit func(m map[string]any)) {
	r.t.Helper()
	p := r.versionFile(nameTag, "manifest.json")
	var m map[string]any
	if err := json.Unmarshal([]byte(mustRead(r.t, p)), &m); err != nil {
		r.t.Fatal(err)
	}
	edit(m)
	data, err := json.Marshal(m)
	if err != nil {
		r.t.Fatal(err)
	}
	writeFile(r.t, p, string(data))
}

// TestServedManifestFieldsMustMatchBundled: each field of the served
// manifest that the install acts on is bound to the tarball's own manifest.
func TestServedManifestFieldsMustMatchBundled(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(m map[string]any)
		want string
	}{
		"entrypoint":         {func(m map[string]any) { m["entrypoint"] = "other.yaml" }, "entrypoint differs"},
		"mockly_min_version": {func(m map[string]any) { m["mockly_min_version"] = "0.0.1" }, "mockly_min_version differs"},
		"footprint":          {func(m map[string]any) { m["footprint"] = map[string]any{} }, "footprint differs"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
			reg := newTestRegistry(t)
			reg.publish("team/api:1.0.0", "v1", 8080)
			reg.editServedManifest("team/api:1.0.0", tc.edit)
			_, _, err := installer(t).Install(context.Background(), specs(reg.ref("team/api:1.0.0")), nil, pack.InstallOptions{})
			if err == nil || !strings.Contains(err.Error(), "does not match the manifest inside") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if n := cacheEntries(t); n != 0 {
				t.Fatalf("cache has %d entries after a rejected pack", n)
			}
		})
	}
}

// TestCheckBundledManifest kills each comparison individually, including the
// ones no archive that passes validation can reach (schema_version).
func TestCheckBundledManifest(t *testing.T) {
	base := func() *pack.Manifest {
		return &pack.Manifest{
			SchemaVersion: 1, Name: "team/api", Tag: "1.0.0", Entrypoint: "mockly.yaml", MocklyMinVersion: "1.2.0",
			Footprint: pack.Footprint{
				"http": {{Port: 8080, Paths: []string{"/a", "/b"}}, {Port: 8081}},
				"grpc": {{Port: 9000, Services: []string{"svc.A/Get"}}},
			},
		}
	}
	if err := pack.CheckBundledManifest(base(), base()); err != nil {
		t.Fatalf("identical manifests: %v", err)
	}
	// nil and empty lists are the same thing once through JSON.
	a, b := base(), base()
	a.Footprint["http"][1].Paths, b.Footprint["http"][1].Paths = nil, []string{}
	a.Footprint["http"][1].Services, b.Footprint["http"][1].Services = []string{}, nil
	if err := pack.CheckBundledManifest(a, b); err != nil {
		t.Fatalf("nil vs empty lists: %v", err)
	}
	// The served copy carries the tarball digest; the bundled one can't.
	a = base()
	a.Tarball = &pack.TarballInfo{SHA256: "abc", SizeBytes: 1}
	if err := pack.CheckBundledManifest(a, base()); err != nil {
		t.Fatalf("tarball field: %v", err)
	}

	for name, tc := range map[string]struct {
		edit func(m *pack.Manifest)
		want string
	}{
		"name":               {func(m *pack.Manifest) { m.Name = "team/other" }, "the tarball is team/other:1.0.0"},
		"tag":                {func(m *pack.Manifest) { m.Tag = "1.0.1" }, "the tarball is team/api:1.0.1"},
		"schema_version":     {func(m *pack.Manifest) { m.SchemaVersion = 2 }, "schema_version differs"},
		"entrypoint":         {func(m *pack.Manifest) { m.Entrypoint = "other.yaml" }, "entrypoint differs"},
		"mockly_min_version": {func(m *pack.Manifest) { m.MocklyMinVersion = "" }, "mockly_min_version differs"},
		"port":               {func(m *pack.Manifest) { m.Footprint["http"][0].Port = 8181 }, "footprint differs"},
		"path changed":       {func(m *pack.Manifest) { m.Footprint["http"][0].Paths[1] = "/c" }, "footprint differs"},
		"path added":         {func(m *pack.Manifest) { m.Footprint["http"][1].Paths = []string{"/x"} }, "footprint differs"},
		"service changed":    {func(m *pack.Manifest) { m.Footprint["grpc"][0].Services[0] = "svc.B/Get" }, "footprint differs"},
		"service added":      {func(m *pack.Manifest) { m.Footprint["http"][0].Services = []string{"svc.A/Get"} }, "footprint differs"},
		"endpoint added": {func(m *pack.Manifest) {
			m.Footprint["grpc"] = append(m.Footprint["grpc"], pack.Endpoint{Port: 9001})
		}, "footprint differs"},
		"endpoint removed": {func(m *pack.Manifest) { m.Footprint["http"] = m.Footprint["http"][:1] }, "footprint differs"},
		"protocol added":   {func(m *pack.Manifest) { m.Footprint["redis"] = []pack.Endpoint{{Port: 6379}} }, "footprint differs"},
		"protocol removed": {func(m *pack.Manifest) { delete(m.Footprint, "grpc") }, "footprint differs"},
		"protocol renamed": {func(m *pack.Manifest) {
			m.Footprint["grpc2"] = m.Footprint["grpc"]
			delete(m.Footprint, "grpc")
		}, "footprint differs"},
	} {
		t.Run(name, func(t *testing.T) {
			// Either side may be the one that differs.
			for _, side := range []string{"bundled", "served"} {
				served, bundled := base(), base()
				if side == "bundled" {
					tc.edit(bundled)
				} else {
					tc.edit(served)
				}
				err := pack.CheckBundledManifest(served, bundled)
				want := tc.want
				if side == "served" && strings.HasPrefix(want, "the tarball is") {
					want = "the tarball is team/api:1.0.0"
				}
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("%s differs: err = %v, want %q", side, err, want)
				}
			}
		})
	}
}

// TestFrozenVerifiesTheCacheAgainstTheLock is the regression test for
// --frozen-lockfile trusting the cache directory: every modification of a
// cached pack — including the two confirmed bypasses (the cached manifest's
// entrypoint pointed outside the entry; a file edited together with its
// CHECKSUMS.sha256 line) — is caught, because the entry is checked against
// the tarball digest the lock pins.
func TestFrozenVerifiesTheCacheAgainstTheLock(t *testing.T) {
	for name, d := range cacheDamages() {
		t.Run(name, func(t *testing.T) {
			t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
			reg := newTestRegistry(t)
			reg.publish("team/api:1.0.0", "genuine", 8080)
			sp := specs(reg.ref("team/api:1.0.0"))
			_, lock, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
			if err != nil {
				t.Fatal(err)
			}
			integrity := lock.Find(reg.host + "/team/api").Integrity
			entry, err := pack.PackCacheDir(strings.TrimPrefix(integrity, "sha256-"))
			if err != nil {
				t.Fatal(err)
			}
			d.apply(t, entry)
			reg.reset()

			got, _, err := installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{Mode: pack.ModeFrozen})
			if d.loads {
				// Still looks like a cache entry: frozen must notice and
				// refuse, not serve it and not quietly replace it.
				if err == nil {
					t.Fatalf("frozen install served a modified cache entry: %q", entrypointBody(t, got[0].Pack))
				}
				for _, want := range []string{"is not what mockly.lock pins as " + integrity, d.verify, "mockly cache clean"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error does not mention %q: %v", want, err)
					}
				}
				if n := reg.count(pack.TarballName); n != 0 {
					t.Errorf("frozen re-downloaded the tarball (%d requests) instead of failing", n)
				}
				return
			}
			// Not a usable entry at all: it counts as not cached, and the
			// pack is fetched again and verified against the lock.
			if err != nil {
				t.Fatalf("frozen install over an unusable entry: %v", err)
			}
			if body := entrypointBody(t, got[0].Pack); !strings.Contains(body, "genuine") {
				t.Fatalf("served %q", body)
			}
			if reg.count(pack.TarballName) != 1 {
				t.Errorf("tarball requests = %d, want the one re-fetch", reg.count(pack.TarballName))
			}
			if err := got[0].Pack.Verify(); err != nil {
				t.Fatalf("the re-fetched entry does not verify: %v", err)
			}
		})
	}
}

// TestUnusableCacheEntryIsRefetchedOutsideFrozenToo: the entrypoint check
// runs on every load, so the "../../evil.yaml" entry is never served in any
// mode.
func TestUnusableCacheEntryIsRefetchedOutsideFrozenToo(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "genuine", 8080)
	sp := specs(reg.ref("team/api:1.0.0"))
	_, lock, err := installer(t).Install(context.Background(), sp, nil, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	integrity := lock.Find(reg.host + "/team/api").Integrity
	entry, _ := pack.PackCacheDir(strings.TrimPrefix(integrity, "sha256-"))
	root := filepath.Dir(filepath.Dir(entry))
	writeFile(t, filepath.Join(root, "evil.yaml"), "protocols: {}\n# evil\n")
	manifestPath := filepath.Join(entry, "content", "manifest.json")
	writeFile(t, manifestPath, strings.Replace(mustRead(t, manifestPath), `"mockly.yaml"`, `"../../../evil.yaml"`, 1))
	if !strings.Contains(mustRead(t, manifestPath), "evil.yaml") {
		t.Fatal("test fixture: the manifest edit did not apply")
	}

	got, _, err := installer(t).Install(context.Background(), sp, lock, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if body := entrypointBody(t, got[0].Pack); !strings.Contains(body, "genuine") || strings.Contains(body, "evil") {
		t.Fatalf("served %q", body)
	}
	if !strings.HasPrefix(got[0].Pack.EntrypointPath(), entry+string(os.PathSeparator)) {
		t.Fatalf("entrypoint %s is outside the cache entry %s", got[0].Pack.EntrypointPath(), entry)
	}
}

// TestInstallWithAnEmptyLock: a lock that pins nothing (`packs: []`) is a
// lock: frozen mode says it is empty, any other mode fills it in. (A lock
// *file* with nothing in it at all is an error before it gets here: see
// TestLoadLockIsStrict.)
func TestInstallWithAnEmptyLock(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	sp := specs(reg.ref("team/api:^1.0.0"))
	path := filepath.Join(t.TempDir(), pack.LockFileName)
	if err := (&pack.LockFile{}).Save(path); err != nil {
		t.Fatal(err)
	}
	empty, err := pack.LoadLock(path)
	if err != nil {
		t.Fatalf("LoadLock of a lock without packs: %v", err)
	}

	_, _, err = installer(t).Install(context.Background(), sp, empty, pack.InstallOptions{Mode: pack.ModeFrozen})
	if err == nil || !strings.Contains(err.Error(), "mockly.lock is empty") {
		t.Fatalf("frozen: err = %v, want it to say the lock is empty", err)
	}
	if n := reg.count("index.json"); n != 0 {
		t.Fatalf("frozen resolved against the registry (%d index requests)", n)
	}
	var log logged
	got, lock, err := log.installer(t).Install(context.Background(), sp, empty, pack.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Entry.ResolvedTag != "1.0.0" || lock.Find(reg.host+"/team/api") == nil {
		t.Fatalf("entry = %+v, lock = %+v", got[0].Entry, lock)
	}
	if log.String() != "" {
		t.Errorf("filling an empty lock was noted as a change: %q", log.String())
	}
}

// TestStoreChecksAnEntrySomebodyElseJustStored: between resolving a pack
// (not cached yet) and storing it, another process may have put the very
// tarball into the cache. The entry is reused — and still has to be the
// pack the registry's manifest described, like one that was downloaded.
func TestStoreChecksAnEntrySomebodyElseJustStored(t *testing.T) {
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	reg := newTestRegistry(t)
	reg.publish("team/api:1.0.0", "v1", 8080)
	reg.publish("team/web:1.0.0", "web", 8081)
	// The registry describes api with a footprint its tarball does not have.
	reg.editServedManifest("team/api:1.0.0", func(m map[string]any) {
		m["footprint"] = map[string]any{"http": []any{map[string]any{"port": 9999}}}
	})
	tarball := []byte(mustRead(t, reg.versionFile("team/api:1.0.0", pack.TarballName)))
	// api is resolved first (one request at a time); while web is being
	// resolved, "another process" stores api's tarball.
	stored := false
	reg.onRequest = func(path string) {
		if strings.HasSuffix(path, "/team/web/1.0.0/manifest.json") && !stored {
			stored = true
			if _, err := pack.StoreCached(pack.DigestBytes(tarball), tarball); err != nil {
				t.Error(err)
			}
		}
	}
	in := &pack.Installer{Client: pack.NewClient(), Concurrency: 1}
	_, _, err := in.Install(context.Background(), specs(reg.ref("team/api:1.0.0"), reg.ref("team/web:1.0.0")), nil, pack.InstallOptions{})
	if !stored {
		t.Fatal("the entry was never stored behind the installer's back: the test proves nothing")
	}
	if err == nil || !strings.Contains(err.Error(), "does not match the manifest inside its pack.tar.gz (footprint differs)") {
		t.Fatalf("err = %v, want the reused entry checked against the served manifest", err)
	}
	if n := reg.count("team/api/1.0.0/" + pack.TarballName); n != 0 {
		t.Errorf("api's tarball was downloaded %d time(s) although it was in the cache by then", n)
	}
}
