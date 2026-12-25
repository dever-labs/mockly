package pack_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// packSource writes a pack source directory and returns it.
func packSource(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if _, ok := files["pack.yaml"]; !ok {
		files["pack.yaml"] = "description: d\n"
	}
	for name, content := range files {
		writeFile(t, filepath.Join(dir, name), content)
	}
	return dir
}

const bodyFileMock = "protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n      - id: pay\n        request: {method: GET, path: /pay}\n        response:\n          status: 200\n          body: {file: ./fixtures/payment.json}\n"

// TestBuildRefusesPacksConsumersCannotLoad is the regression test for
// `mockly pack` (and so `mockly publish`) accepting packs that every
// consumer then rejects — after the immutable version was already
// published. Each of these built fine, because Build loaded the config with
// the author's directory and environment and never validated it the way
// `mockly start` does.
func TestBuildRefusesPacksConsumersCannotLoad(t *testing.T) {
	t.Setenv("HOME", "/home/author") // set for the author; never for a consumer's pack load
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	onAdmin := "      - id: m\n        listener: admin\n        request: {method: GET, path: /x}\n        response: {status: 200}\n"
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"body file not covered by include:": {
			map[string]string{"mockly.yaml": bodyFileMock, "fixtures/payment.json": `{"ok":true}`},
			"fixtures/payment.json",
		},
		"${HOME} in a body": {
			map[string]string{"mockly.yaml": httpCfg("8080", httpMock("home", "/home", `"${HOME}"`))},
			"undefined variable(s) referenced with no default: HOME",
		},
		"mock naming an undeclared listener": {
			map[string]string{"mockly.yaml": httpCfg("8080", onAdmin)},
			`names listener "admin", which the pack does not declare`,
		},
		"duplicate mock id": {
			map[string]string{"mockly.yaml": httpCfg("8080", httpMock("dup", "/a", "a"), httpMock("dup", "/b", "b"))},
			`duplicate mock id "dup"`,
		},
		"config include: whose files are not bundled": {
			map[string]string{
				"mockly.yaml":     "include: [\"more/*.yaml\"]\n" + httpCfg("8080", httpMock("a", "/a", "a")),
				"more/extra.yaml": httpCfg("8080", httpMock("b", "/b", "b")),
			},
			`include "more/*.yaml": no files matched`,
		},
		"openapi spec not bundled": {
			map[string]string{
				"mockly.yaml":  "protocols:\n  http:\n    enabled: true\n    port: 8080\n    openapi: ./openapi.yaml\n",
				"openapi.yaml": "openapi: 3.0.0\ninfo: {title: t, version: \"1\"}\npaths: {}\n",
			},
			"openapi.yaml",
		},
	} {
		for _, dryRun := range []bool{false, true} {
			mode := map[bool]string{false: "build", true: "dry run"}[dryRun]
			t.Run(name+"/"+mode, func(t *testing.T) {
				dir := packSource(t, tc.files)
				out := filepath.Join(t.TempDir(), "p.tar.gz")
				_, err := pack.Build(dir, ref, pack.BuildOptions{OutputPath: out, DryRun: dryRun})
				if err == nil {
					t.Fatal("the pack was built")
				}
				if !strings.Contains(err.Error(), "this pack would fail to load for consumers: ") || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want the consumer-side failure (%q), marked as such", err, tc.want)
				}
				if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
					t.Fatalf("a tarball was left behind (stat err = %v)", statErr)
				}
			})
		}
	}

	// Bundling what is referenced, or giving the variable a default, fixes it.
	for name, files := range map[string]map[string]string{
		"body file listed under include:": {"pack.yaml": "include: [\"fixtures/*\"]\n", "mockly.yaml": bodyFileMock, "fixtures/payment.json": `{"ok":true}`},
		"variable with a default":         {"mockly.yaml": httpCfg("8080", httpMock("home", "/home", `"${HOME:-/srv}"`))},
		"variable from vars:":             {"mockly.yaml": "vars: {HOME: /srv}\n" + httpCfg("8080", httpMock("home", "/home", `"${HOME}"`))},
		"included config bundled": {
			"pack.yaml":       "include: [\"more/*.yaml\"]\n",
			"mockly.yaml":     "include: [\"more/*.yaml\"]\n" + httpCfg("8080", httpMock("a", "/a", "a")),
			"more/extra.yaml": httpCfg("8080", httpMock("b", "/b", "b")),
		},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := pack.Build(packSource(t, files), ref, pack.BuildOptions{OutputPath: filepath.Join(t.TempDir(), "p.tar.gz")})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pack.CheckLoadable(res.TarballPath); err != nil {
				t.Fatalf("CheckLoadable of what Build produced: %v", err)
			}
		})
	}
}

// TestBuildDescribesThePackAsConsumersSeeIt: the manifest's footprint and
// the mock summaries come from the consumer-side load, not from the author's
// environment — otherwise the footprint cross-check would refuse the pack on
// every consumer's machine.
func TestBuildDescribesThePackAsConsumersSeeIt(t *testing.T) {
	t.Setenv("PAY_PORT", "9999")
	dir := packSource(t, map[string]string{
		"mockly.yaml": "protocols:\n  http:\n    enabled: true\n    port: ${PAY_PORT:-8080}\n    mocks:\n" + httpMock("pay", "/pay", "pay"),
	})
	res, err := pack.Build(dir, mustRef(t, "reg.example/team/api:1.0.0"), pack.BuildOptions{OutputPath: filepath.Join(t.TempDir(), "p.tar.gz")})
	if err != nil {
		t.Fatal(err)
	}
	if eps := res.Manifest.Footprint["http"]; len(eps) != 1 || eps[0].Port != 8080 {
		t.Fatalf("footprint = %+v, want http on 8080 (the port a consumer gets), not the author's PAY_PORT", res.Manifest.Footprint)
	}

	// Settings a consumer's Mockly ignores are reported at build time.
	dir = packSource(t, map[string]string{
		"mockly.yaml": "protocols:\n  http:\n    enabled: true\n    port: 8080\n    record: {enabled: true, target: \"http://upstream.test\"}\n    mocks:\n" + httpMock("pay", "/pay", "pay"),
	})
	res, err = pack.Build(dir, mustRef(t, "reg.example/team/api:1.0.0"), pack.BuildOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "record") {
		t.Fatalf("warnings = %q, want the ignored record mode reported", res.Warnings)
	}
}

// TestCheckLoadableRefusesTarballConsumersCannotLoad: the check a registry
// client runs on a tarball it did not build itself (`mockly publish
// <tarball>`), on tarballs made by something other than this Build.
func TestCheckLoadableRefusesTarballConsumersCannotLoad(t *testing.T) {
	write := func(entries []tarEntry) string {
		path := filepath.Join(t.TempDir(), "p.tar.gz")
		if err := os.WriteFile(path, craftTarball(t, entries), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	dup := httpCfg("8080", httpMock("dup", "/a", "a"), httpMock("dup", "/b", "b"))
	for name, tc := range map[string]struct {
		entrypoint string
		want       []string
	}{
		"invalid config":             {dup, []string{"this pack would fail to load for consumers", `duplicate mock id "dup"`, "team/api:1.0.0"}},
		"footprint not its config's": {httpCfg("8080", httpMock("a", "/a", "a")), []string{"this pack would fail to load for consumers", "does not declare everything its mock config binds: http on port 8080", "declared nothing", "actual http on 8080"}},
	} {
		t.Run(name, func(t *testing.T) {
			// entriesWithChecksums writes a manifest with an empty footprint.
			_, err := pack.CheckLoadable(write(entriesWithChecksums([]tarEntry{{name: "mockly.yaml", body: tc.entrypoint}})))
			if err == nil {
				t.Fatal("CheckLoadable accepted it")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("err = %v, want it to mention %q", err, w)
				}
			}
		})
	}
	if _, err := pack.CheckLoadable(write(validEntries())); err != nil {
		t.Fatalf("a loadable tarball was refused: %v", err)
	}
}

// TestBuildRequiresAnExactVersion is the regression test for `mockly pack -t`
// accepting refs that can never be published: no tag built into
// ".../latest/", a range into ".../^1.0.0/".
func TestBuildRequiresAnExactVersion(t *testing.T) {
	dir := packSource(t, map[string]string{"mockly.yaml": httpCfg("8080", httpMock("a", "/a", "a"))})
	for _, tag := range []string{"", ":latest", ":^1.0.0", ":~1.2.0"} {
		for _, dryRun := range []bool{false, true} {
			t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
			_, err := pack.Build(dir, mustRef(t, "reg.example/team/kc"+tag), pack.BuildOptions{DryRun: dryRun})
			if err == nil || !strings.Contains(err.Error(), "exact version") || !strings.Contains(err.Error(), "e.g. reg.example/team/kc:1.0.0") {
				t.Fatalf("tag %q (dry run %v): err = %v, want an exact version required, with an example", tag, dryRun, err)
			}
			root, rootErr := pack.BuildsRoot()
			if rootErr != nil {
				t.Fatal(rootErr)
			}
			if _, statErr := os.Stat(root); !os.IsNotExist(statErr) {
				t.Fatalf("tag %q: something was written to the build store (stat err = %v)", tag, statErr)
			}
		}
	}
	// Build metadata is not part of a pack version (two spellings of one
	// version): refused by the tag grammar, before anything is built.
	if _, err := pack.Build(dir, pack.Reference{Host: "reg.example", Namespace: "team", Name: "kc", Tag: "1.0.0+build.5"}, pack.BuildOptions{DryRun: true}); err == nil || !strings.Contains(err.Error(), "build metadata") {
		t.Fatalf("tag 1.0.0+build.5: err = %v, want build metadata refused", err)
	}
	for _, tag := range []string{"1.0.0", "2.3.0-rc.1"} {
		if _, err := pack.Build(dir, mustRef(t, "reg.example/team/kc:"+tag), pack.BuildOptions{DryRun: true}); err != nil {
			t.Fatalf("tag %q: %v", tag, err)
		}
	}
}

// TestBuildEnforcesTarballSizeLimit is the regression test for `mockly pack`
// building a tarball over the size limit that `mockly publish` (and every
// client) then refused. The limit is lowered for the test.
func TestBuildEnforcesTarballSizeLimit(t *testing.T) {
	dir := packSource(t, map[string]string{"mockly.yaml": httpCfg("8080", httpMock("a", "/a", "a"))})
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	res, err := pack.Build(dir, ref, pack.BuildOptions{OutputPath: filepath.Join(t.TempDir(), "p.tar.gz")})
	if err != nil {
		t.Fatal(err)
	}
	size := res.Tarball.SizeBytes

	defer pack.SetMaxBuiltTarballBytes(size - 1)()
	for _, dryRun := range []bool{false, true} {
		out := filepath.Join(t.TempDir(), "p.tar.gz")
		_, err := pack.Build(dir, ref, pack.BuildOptions{OutputPath: out, DryRun: dryRun})
		if err == nil || !strings.Contains(err.Error(), "over the limit") || !strings.Contains(err.Error(), "include:") {
			t.Fatalf("dry run %v: err = %v, want the size limit enforced", dryRun, err)
		}
		if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
			t.Fatalf("dry run %v: an oversized tarball was left behind (stat err = %v)", dryRun, statErr)
		}
	}
	pack.SetMaxBuiltTarballBytes(size)
	if _, err := pack.Build(dir, ref, pack.BuildOptions{DryRun: true}); err != nil {
		t.Fatalf("a tarball of exactly the limit: %v", err)
	}
}

// TestBuiltFootprintSurvivesTheStrictReader is the regression test for the
// strict manifest reader skipping an endpoint's passive_ports: every pack
// with an FTP server was built with the range in its footprint, read back
// without it, and then refused by Build's own CheckLoadable (and by every
// consumer) as declaring less than its config binds. What Build writes must
// read back as written, for every protocol with something besides a port.
func TestBuiltFootprintSurvivesTheStrictReader(t *testing.T) {
	dir := packSource(t, map[string]string{"mockly.yaml": `protocols:
  ftp:
    enabled: true
    port: 2121
    passive_port_start: 40000
  coap:
    enabled: true
    port: 5683
    mocks:
      - {id: temp, method: GET, path: /sensors/temp, response: {code: "2.05", payload: "21"}}
  graphql:
    enabled: true
    port: 4000
    path: /gql
  grpc:
    enabled: true
    port: 9000
`})
	res, err := pack.Build(dir, mustRef(t, "reg.example/team/ftp-coap:1.0.0"), pack.BuildOptions{OutputPath: filepath.Join(t.TempDir(), "p.tar.gz")})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if ftp := res.Manifest.Footprint["ftp"]; len(ftp) != 1 || ftp[0].PassivePorts == nil || *ftp[0].PassivePorts != (pack.PortRange{From: 40000, To: 40999}) {
		t.Fatalf("fixture: the built ftp footprint is %+v, want the passive range 40000-40999", ftp)
	}
	info, err := pack.InspectArchiveFile(res.TarballPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(info.Manifest.Footprint, res.Manifest.Footprint) {
		t.Fatalf("footprint read back = %+v\nwant as built %+v", info.Manifest.Footprint, res.Manifest.Footprint)
	}
	if _, err := pack.CheckLoadable(res.TarballPath); err != nil {
		t.Fatalf("a consumer would refuse the pack: %v", err)
	}
}

// TestBuildDescribesOnlyWhatItBundles: the manifest's footprint, the mock
// summaries and the warnings come from the files that are bundled, not from
// the author's directory. Here mockly.yaml includes "more/*.yaml" and the
// directory has more/b.yaml (a Redis server) that pack.yaml does not
// bundle: a consumer gets no Redis, so neither does the manifest.
func TestBuildDescribesOnlyWhatItBundles(t *testing.T) {
	dir := packSource(t, map[string]string{
		"pack.yaml":   "description: d\ninclude:\n  - more/a.yaml\n",
		"mockly.yaml": "include: [\"more/*.yaml\"]\n" + httpCfg("8080", httpMock("a", "/a", "a")),
		"more/a.yaml": "protocols:\n  http:\n    mocks:\n      - id: from-a\n        request: {method: GET, path: /from-a}\n        response: {status: 200}\n",
		"more/b.yaml": "protocols:\n  redis:\n    enabled: true\n    port: 6379\n    mocks:\n      - {id: not-bundled, command: GET, key: k, response: {type: string, value: v}}\n" +
			"  http:\n    record: {enabled: true, target: \"http://upstream.example\"}\n",
	})
	res, err := pack.Build(dir, mustRef(t, "reg.example/team/api:1.0.0"), pack.BuildOptions{OutputPath: filepath.Join(t.TempDir(), "p.tar.gz")})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.Manifest.Footprint["redis"]; ok {
		t.Errorf("footprint = %+v: it declares the Redis server of a file that is not bundled", res.Manifest.Footprint)
	}
	var ids []string
	for _, m := range res.Info.Mocks {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, " ") != "a from-a" {
		t.Errorf("info.json mocks = %v, want a and from-a", ids)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %q, about a file that is not bundled", res.Warnings)
	}
}

// TestBuildBundlesTheBytesItChecked: once the staged copies are checked and
// loaded the source directory is not read again; a file edited after that
// point does not reach the tarball, which holds what was checked.
func TestBuildBundlesTheBytesItChecked(t *testing.T) {
	src := sampleSource(t)
	victim := filepath.Join(src, "fixtures", "a.json")
	before := readFileT(t, victim)
	defer pack.SetStagedHook(func() {
		if err := os.WriteFile(victim, []byte(strings.Repeat("x", len(before))), 0o644); err != nil {
			t.Error(err)
		}
	})()
	out := filepath.Join(t.TempDir(), "p.tar.gz")
	if _, err := pack.Build(src, mustRef(t, "reg.example/team/api:1.0.0"), pack.BuildOptions{OutputPath: out}); err != nil {
		t.Fatalf("an edit after the check failed the build: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	a, err := pack.ReadArchive(data)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(a.Files["fixtures/a.json"]); got != before {
		t.Fatalf("bundled fixtures/a.json = %q, want the checked %q", got, before)
	}
}

// TestBuildFailsWhenTheConsumerCheckFails: the finished tarball is put
// through CheckLoadable, and a failure there fails the build and removes
// the tarball. (Here the check cannot even make its directory.)
func TestBuildFailsWhenTheConsumerCheckFails(t *testing.T) {
	src := sampleSource(t)
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	defer pack.SetBuildOutputHook(func(string) {
		for _, v := range []string{"TMPDIR", "TMP", "TEMP"} {
			t.Setenv(v, filepath.Join(notADir, "tmp"))
		}
	})()
	out := filepath.Join(t.TempDir(), "p.tar.gz")
	if _, err := pack.Build(src, mustRef(t, "reg.example/team/api:1.0.0"), pack.BuildOptions{OutputPath: out}); err == nil {
		t.Fatal("the build succeeded without its consumer check")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("the tarball was left behind (stat: %v)", err)
	}
}

func readFileT(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestAFailedRebuildKeepsThePreviousTarball is the regression test for Build
// writing the tarball in place at its final path: a rebuild that failed
// (here its output is damaged before it is checked) truncated, then
// removed, the good tarball the previous build had left there. The new
// tarball is now written next to it and only renamed into place once it
// has passed every check.
func TestAFailedRebuildKeepsThePreviousTarball(t *testing.T) {
	src := sampleSource(t)
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	outDir := t.TempDir()
	out := filepath.Join(outDir, "p.tar.gz")
	if _, err := pack.Build(src, ref, pack.BuildOptions{OutputPath: out}); err != nil {
		t.Fatal(err)
	}
	good := readFileT(t, out)

	writeFile(t, filepath.Join(src, "fixtures/a.json"), `{"a":"changed"}`)
	restore := pack.SetBuildOutputHook(func(path string) {
		if path == out {
			t.Error("the tarball is being written at its final path")
		}
		if err := os.WriteFile(path, []byte("not a tarball"), 0o644); err != nil {
			t.Error(err)
		}
	})
	_, err := pack.Build(src, ref, pack.BuildOptions{OutputPath: out})
	restore()
	if err == nil {
		t.Fatal("the build succeeded with a damaged tarball")
	}
	if got := readFileT(t, out); got != good {
		t.Fatalf("a failed rebuild changed the previous tarball (%d bytes, was %d)", len(got), len(good))
	}
	entries, _ := os.ReadDir(outDir)
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("the output directory holds %v, want only p.tar.gz", names)
	}
}
