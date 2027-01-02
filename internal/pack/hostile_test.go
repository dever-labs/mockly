package pack_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// hostileBudget is the most any pack operation may allocate — in total, and
// at its peak — on any input, however it is shaped. The inputs below are all
// within the encoded size caps (a few KiB to a few MiB compressed); what they
// attack is the decoded size.
//
// The budget is set by the largest pack that is valid, not by anything an
// input claims: 10,000 files with the longest names cost about 2.5 KiB of
// bookkeeping each to walk (25 MiB) and about twice that to extract or to
// re-verify file by file. Everything refused is refused for far less.
const hostileBudget = 64 << 20

// hostileTotalBudget is what an operation may allocate in total, garbage
// included: hostileBudget, except on Windows and macOS. On Windows the Go
// runtime makes two copies of the path on every file syscall — an
// extended-length (`\\?\`) copy for a path over 248 characters
// (os.fixLongPath) and a UTF-16 one (syscall.UTF16PtrFromString), against
// one byte copy on Unix —
// and a directory entry keeps its full path (for os.SameFile). For the
// 9,900 files of 254-byte paths in their own directories that is about 4 KiB
// more garbage per file on extraction and 2 KiB on re-verification: CI
// measured StoreCachedFile at 92 MiB and Verify at 76 MiB in total there
// with the same peak heap growth as on Linux (31 and 38 MiB). Garbage is
// not content held in memory; the peak, judged against hostileBudget
// everywhere, is the bound that matters.
//
// On macOS, where the runtime walks directories through libc
// (os/dir_darwin.go) rather than getdents, CI measured Verify at 70.5 MiB in
// total for those 9,900 directories, with the same 37 MiB peak as on Linux.
var hostileTotalBudget = func() uint64 {
	switch runtime.GOOS {
	case "windows":
		return 2 * hostileBudget
	case "darwin":
		return hostileBudget * 3 / 2
	}
	return hostileBudget
}()

// padJSON returns `prefix + element,element,... + suffix` filled up to
// exactly size bytes with as many elements as fit (the last padding is
// white space, which JSON allows anywhere).
func padJSON(prefix, element, suffix string, size int) string {
	n := (size - len(prefix) - len(suffix) + 1) / (len(element) + 1)
	body := strings.Repeat(element+",", n-1) + element
	doc := prefix + body + strings.Repeat(" ", size-len(prefix)-len(body)-len(suffix)) + suffix
	if len(doc) != size {
		panic(fmt.Sprintf("padJSON built %d bytes, want %d", len(doc), size))
	}
	return doc
}

const infoPrefix = `{"schema_version":1,"name":"team/api","tag":"1.0.0",`

// hostileShape is one input built to make a pack operation hold far more
// memory than the input's size.
type hostileShape struct {
	name string
	// tarball builds the pack. inspect is what InspectArchive must say about
	// it ("" = it is a valid pack); publish likewise for PublishFile.
	tarball          func(t *testing.T) []byte
	inspect, publish string
}

// formatTarball writes entries in one tar format: USTAR splits a long name
// into the header's prefix field (no extended headers at all), PAX — what
// Build writes — puts it in an extended header.
func formatTarball(t *testing.T, format tar.Format, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o644, Size: int64(len(e.body)), Typeflag: tar.TypeReg, Format: format}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// deepNames returns n distinct 254-byte file names, 32 segments deep, each in
// a directory of its own.
func deepNames(n int) []tarEntry {
	out := make([]tarEntry, n)
	shared := strings.Repeat("dddddd/", 30) // 30 directories
	for i := range out {
		out[i] = tarEntry{name: fmt.Sprintf("%sd%05d/%s%05d.json", shared, i, strings.Repeat("f", 26), i), body: "x"}
	}
	return out
}

func hostileShapes() []hostileShape {
	withInfo := func(info string) func(*testing.T) []byte {
		return func(t *testing.T) []byte { return packWithMetadata(t, okManifestJSON, info) }
	}
	withManifest := func(manifest string) func(*testing.T) []byte {
		return func(t *testing.T) []byte { return packWithMetadata(t, manifest, okInfoJSON) }
	}
	manifestPrefix := `{"schema_version":1,"name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{"http":`
	return []hostileShape{
		{
			// The blocker: 1,398,080 empty mocks in 4 MiB (a 4.6 KiB tarball)
			// decoded to 64 MiB of structs, and to 390 MiB by the time the
			// registry had re-serialised them.
			name:    "info.json: 4 MiB of empty mocks (over the size cap)",
			tarball: withInfo(padJSON(infoPrefix+`"mocks":[`, "{}", "]}", 4<<20)),
			inspect: "info.json is 4194304 bytes, over the 2097152-byte limit",
		},
		{
			name:    "info.json: empty mocks up to the size cap",
			tarball: withInfo(padJSON(infoPrefix+`"mocks":[`, "{}", "]}", pack.MaxInfoBytes)),
			inspect: "mocks has too many entries",
		},
		{
			name:    "info.json: exactly the mock limit, then padding to the cap",
			tarball: withInfo(infoPrefix + `"mocks":` + repeatJSON("{}", pack.MaxInfoMocks) + strings.Repeat(" ", pack.MaxInfoBytes-len(infoPrefix)-3*pack.MaxInfoMocks-10) + "}"),
		},
		{
			name:    "info.json: empty tags up to the size cap",
			tarball: withInfo(padJSON(infoPrefix+`"tags":[`, `""`, "]}", pack.MaxInfoBytes)),
			inspect: "tags has too many entries",
		},
		{
			name:    "info.json: deeply nested unknown value",
			tarball: withInfo(infoPrefix + `"x":` + strings.Repeat("[", 1<<20-100) + strings.Repeat("]", 1<<20-100) + "}"),
			inspect: "nested more than 16 levels deep",
		},
		{
			name:    "info.json: one huge string",
			tarball: withInfo(infoPrefix + `"description":"` + strings.Repeat("a", pack.MaxInfoBytes-len(infoPrefix)-20) + `"}`),
			inspect: "description is longer than",
		},
		{
			name:    "info.json: one huge unknown string",
			tarball: withInfo(infoPrefix + `"future":"` + strings.Repeat("a", pack.MaxInfoBytes-len(infoPrefix)-20) + `"}`),
		},
		{
			name:    "info.json: unknown keys up to the size cap",
			tarball: withInfo(padJSON(infoPrefix+`"x":{`, `"a":0`, "}}", pack.MaxInfoBytes)),
		},
		{
			// Every "<" becomes six bytes when the registry re-serialises the
			// document: 1.9 MiB in, 11 MiB out — unless that is refused first.
			name:    "info.json: strings that grow sixfold when re-serialised",
			tarball: withInfo(infoPrefix + `"mocks":` + repeatJSON(`{"surface":"`+strings.Repeat("<", 8000)+`"}`, 240) + "}"),
			publish: "info.json would be more than",
		},
		{
			name:    "manifest.json: empty endpoints up to the size cap",
			tarball: withManifest(padJSON(manifestPrefix+"[", "{}", "]}}", pack.MaxManifestBytes)),
			inspect: "the footprint of http has too many entries",
		},
		{
			name:    "manifest.json: empty paths up to the size cap",
			tarball: withManifest(padJSON(manifestPrefix+`[{"paths":[`, `""`, "]}]}}", pack.MaxManifestBytes)),
			inspect: "more than 16384",
		},
		{
			// Valid as bundled, but too large once the registry has added
			// the tarball digest and indented it.
			name:    "manifest.json: the most endpoints and paths that fit",
			tarball: withManifest(manifestPrefix + repeatJSON(`{"port":1,"paths":["/a","/b","/c","/d"]}`, pack.MaxFootprintEndpoints) + "}}"),
			publish: "manifest.json is ",
		},
		{
			name:    "manifest.json: 3000 endpoints, which still fit when served",
			tarball: withManifest(manifestPrefix + repeatJSON(`{"port":1,"paths":["/a"]}`, 3000) + "}}"),
		},
		{
			// strings.Split over this cost 85 MiB.
			name: "CHECKSUMS.sha256: blank lines up to the size cap",
			tarball: func(t *testing.T) []byte {
				return packWithChecksums(t, checksumLine("mockly.yaml", "protocols: {}\n")+checksumLine("a.txt", "a")+strings.Repeat("\n", pack.MaxChecksumsBytes-200))
			},
			inspect: "is blank",
		},
		{
			name: "CHECKSUMS.sha256: a million short lines",
			tarball: func(t *testing.T) []byte {
				return packWithChecksums(t, checksumLine("mockly.yaml", "protocols: {}\n")+checksumLine("a.txt", "a")+strings.Repeat("a\n", 1<<20))
			},
			inspect: "malformed CHECKSUMS.sha256 line 3",
		},
		{
			name: "CHECKSUMS.sha256: one file's line repeated up to the size cap",
			tarball: func(t *testing.T) []byte {
				line := checksumLine("a.txt", "a")
				return packWithChecksums(t, checksumLine("mockly.yaml", "protocols: {}\n")+strings.Repeat(line, (pack.MaxChecksumsBytes-200)/len(line)))
			},
			inspect: "more than once",
		},
		{
			// 220 MiB of extended headers took six seconds to refuse.
			name: "tar: 220 x 1 MiB of PAX extended headers",
			tarball: func(t *testing.T) []byte {
				return gzipTar(t, func(_ *tar.Writer, raw *gzip.Writer) {
					header := paxHeaderBlock(1<<20 - 64)
					for i := 0; i < 220; i++ {
						if _, err := raw.Write(header); err != nil {
							t.Fatal(err)
						}
					}
					if _, err := raw.Write(append(rawValidPack(), tarEnd...)); err != nil {
						t.Fatal(err)
					}
				})
			},
			inspect: "bytes of extended tar headers",
		},
		{
			name: "tar: 9,900 files with 254-byte names, 32 levels deep, a directory each",
			tarball: func(t *testing.T) []byte {
				return formatTarball(t, tar.FormatUSTAR, validEntries(deepNames(9900)...))
			},
		},
		{
			name: "tar: 9,900 names that each need an extended header",
			tarball: func(t *testing.T) []byte {
				extra := make([]tarEntry, 9900)
				for i := range extra {
					extra[i] = tarEntry{name: fmt.Sprintf("d/%s%05d", strings.Repeat("f", 115), i), body: "x"}
				}
				return formatTarball(t, tar.FormatPAX, validEntries(extra...))
			},
			inspect: "bytes of extended tar headers",
		},
		{
			name: "tar: more entries than a pack may have",
			tarball: func(t *testing.T) []byte {
				extra := make([]tarEntry, 20000)
				for i := range extra {
					extra[i] = tarEntry{name: fmt.Sprintf("f%05d", i), body: "x"}
				}
				return craftTarball(t, validEntries(extra...))
			},
			inspect: "more than 10000 entries",
		},
	}
}

// TestHostileInputsUseBoundedMemory is the regression test for decoded-size
// amplification: an otherwise valid 4.6 KiB tarball whose info.json was 4 MiB
// of `{},` took a registry to 390 MiB of heap in PublishFile (1.4 GB for four
// concurrent uploads, in a 512Mi pod) and a client to 200 MiB per pack.
//
// Every hostile shape goes through every operation that reads a pack — the
// walker, a registry publish, a mirror import, a client's cache store, a
// frozen re-verification of a cache entry — and each must finish (refusing
// the input, or accepting it where it is in fact within every limit) inside
// hostileBudget, in total allocation and in peak heap growth.
func TestHostileInputsUseBoundedMemory(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and walks a few dozen crafted archives")
	}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	for _, shape := range hostileShapes() {
		t.Run(shape.name, func(t *testing.T) {
			t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
			tb := shape.tarball(t)
			sum := sha256.Sum256(tb)
			digest := hex.EncodeToString(sum[:])
			path := filepath.Join(t.TempDir(), "pack.tar.gz")
			if err := os.WriteFile(path, tb, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Logf("tarball: %d bytes", len(tb))
			tb = nil //nolint:ineffassign,wastedassign // not part of what is measured

			check := func(what string, err error, want string, valid bool) {
				t.Helper()
				switch {
				case valid && err != nil:
					t.Errorf("%s: %v, want it accepted", what, err)
				case !valid && err == nil:
					t.Errorf("%s accepted it, want an error containing %q", what, want)
				case !valid && !strings.Contains(err.Error(), want):
					t.Errorf("%s: %v, want an error containing %q", what, err, want)
				}
			}
			measure := func(what string, fn func()) {
				t.Helper()
				measureMemoryWithinTotal(t, what, hostileBudget, hostileTotalBudget, fn)
			}

			measure("InspectArchive", func() {
				_, err := pack.InspectArchiveFile(path)
				check("InspectArchive", err, shape.inspect, shape.inspect == "")
			})

			publishWant := shape.inspect + shape.publish
			upstream := pack.Layout{Root: t.TempDir()}
			staged := stageCopy(t, upstream, path)
			measure("PublishFile", func() {
				_, err := upstream.PublishFile(ref, staged, digest, time.Now())
				check("PublishFile", err, publishWant, publishWant == "")
			})

			// A mirror importing it: with what the upstream serves if it got
			// published, else with served documents made up to match.
			manifestRaw := []byte(fmt.Sprintf(`{"schema_version":1,"name":"team/api","tag":"1.0.0","entrypoint":"mockly.yaml","footprint":{},"tarball":{"sha256":%q,"size_bytes":1}}`, digest))
			infoRaw := []byte(okInfoJSON)
			if publishWant == "" {
				verDir := filepath.Join(upstream.Root, "v1/packs/team/api/1.0.0")
				manifestRaw, infoRaw = []byte(mustRead(t, filepath.Join(verDir, "manifest.json"))), []byte(mustRead(t, filepath.Join(verDir, "info.json")))
			}
			mirror := pack.Layout{Root: t.TempDir()}
			pulled := stageCopy(t, mirror, path)
			measure("ImportFile", func() {
				err := mirror.ImportFile(ref, manifestRaw, infoRaw, pulled, time.Now())
				check("ImportFile", err, "", publishWant == "")
			})

			measure("StoreCachedFile", func() {
				_, err := pack.StoreCachedFile("sha256-"+digest, path)
				check("StoreCachedFile", err, shape.inspect, shape.inspect == "")
			})

			// Verify of a cache entry holding it. Where the store refused it,
			// an entry is planted the way a tampered cache would have one.
			entry, err := pack.PackCacheDir(digest)
			if err != nil {
				t.Fatal(err)
			}
			if shape.inspect != "" {
				writeFile(t, filepath.Join(entry, "content", "manifest.json"), okManifestJSON)
				writeFile(t, filepath.Join(entry, "content", "mockly.yaml"), "protocols: {}\n")
				if err := os.Link(path, filepath.Join(entry, "pack.tar.gz")); err != nil {
					data, rerr := os.ReadFile(path)
					if rerr != nil {
						t.Fatal(rerr)
					}
					if err := os.WriteFile(filepath.Join(entry, "pack.tar.gz"), data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			cached, err := pack.LoadCached("sha256-" + digest)
			if err != nil || cached == nil {
				t.Fatalf("LoadCached = %v, %v", cached, err)
			}
			measure("CachedPack.Verify", func() {
				check("Verify", cached.Verify(), shape.inspect, shape.inspect == "")
			})
		})
	}
}

// TestHostileServedDocumentsUseBoundedMemory covers the documents a registry
// serves: a 4 MiB index.json of `{},` was 1,398,086 versions and 394 MiB of
// allocation in a client (a CI job) that merely asked what versions exist.
func TestHostileServedDocumentsUseBoundedMemory(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parse func([]byte) error
		doc   string
		want  string
	}{
		{"index.json: empty versions up to the size cap", parseIndexErr, padJSON(`{"schema_version":1,"versions":[`, "{}", "]}", pack.MaxIndexBytes), "versions has too many entries"},
		{"index.json: nested arrays", parseIndexErr, `{"schema_version":1,"versions":` + strings.Repeat("[", 2<<20) + strings.Repeat("]", 2<<20) + "}", "a version is not an object"},
		{"index.json: deeply nested unknown value", parseIndexErr, `{"schema_version":1,"x":` + strings.Repeat(`{"a":`, 600000) + "1" + strings.Repeat("}", 600000) + "}", "nested more than 16 levels deep"},
		{"index.json: one huge string", parseIndexErr, `{"schema_version":1,"name":"` + strings.Repeat("a", pack.MaxIndexBytes-64) + `"}`, "name is longer than"},
		{"index.json: unknown keys up to the size cap", parseIndexErr, padJSON(`{"schema_version":1,"x":[`, `{"a":"b"}`, "]}", pack.MaxIndexBytes), ""},
		{"index.json: keys up to the size cap", parseIndexErr, padJSON(`{"schema_version":1,"a0":0,`, `"a":0`, "}", pack.MaxIndexBytes), "more than once"},
		{"manifest.json: empty endpoints up to the size cap", parseManifestErr, padJSON(`{"schema_version":1,"footprint":{"http":[`, "{}", "]}}", pack.MaxManifestBytes), "too many entries"},
		{"manifest.json: empty protocols up to the size cap", parseManifestErr, padJSON(`{"schema_version":1,"footprint":{`, `"":[]`, "}}", pack.MaxManifestBytes), "more than once"},
		{"info.json: empty mocks up to the size cap", parseInfoErr, padJSON(`{"schema_version":1,"mocks":[`, "{}", "]}", pack.MaxInfoBytes), "mocks has too many entries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := []byte(tc.doc)
			// The document itself is the caller's; reading it may cost a
			// small multiple of its size at the very most (the worst is a
			// manifest of empty endpoints: 3 bytes each as written, 64 as
			// a struct, of which only 4096 are ever read).
			measureMemoryWithin(t, "parse", uint64(5*len(doc)), func() {
				err := tc.parse(doc)
				if tc.want == "" && err != nil {
					t.Errorf("err = %v, want it accepted", err)
				}
				if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
					t.Errorf("err = %v, want %q", err, tc.want)
				}
			})
		})
	}
}

// TestExtractMakesEachDirectoryOnce: extracting a pack creates only the
// directories that are missing, one Mkdir each, instead of an os.MkdirAll
// per file (which Stats the directory, fails, Stats the parent, and only
// then makes it). The syscalls themselves can't be counted from here; what
// they leave behind can — every path syscall copies its path, and on
// Windows twice over (see hostileTotalBudget). For 9,900 files in a
// directory each, MkdirAll cost 53 MiB in total on Linux; this costs 41.
func TestExtractMakesEachDirectoryOnce(t *testing.T) {
	if testing.Short() || raceEnabled || runtime.GOOS == "windows" {
		t.Skip("SKIPPED: an allocation bound measured on Linux without the race detector")
	}
	t.Setenv("MOCKLY_CACHE_DIR", t.TempDir())
	tb := formatTarball(t, tar.FormatUSTAR, validEntries(deepNames(9900)...))
	sum := sha256.Sum256(tb)
	path := filepath.Join(t.TempDir(), "pack.tar.gz")
	if err := os.WriteFile(path, tb, 0o600); err != nil {
		t.Fatal(err)
	}
	measureMemoryWithin(t, "StoreCachedFile", 47<<20, func() {
		if _, err := pack.StoreCachedFile("sha256-"+hex.EncodeToString(sum[:]), path); err != nil {
			t.Error(err)
		}
	})
}
