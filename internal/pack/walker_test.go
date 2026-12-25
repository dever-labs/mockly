package pack_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// rawPack hand-builds the raw tar bytes (no end-of-archive marker) of a
// valid pack with the given extra source files. tarName, if set for an
// entry, is the name written to the tar header while CHECKSUMS.sha256 lists
// the entry under its ordinary name.
func rawPack(tarName map[string]string, extra ...tarEntry) []byte {
	var out []byte
	for _, e := range validEntries(extra...) {
		name := e.name
		if n, ok := tarName[name]; ok {
			name = n
		}
		out = append(out, rawTarEntry(name, tar.TypeReg, int64(len(e.body)), []byte(e.body))...)
	}
	return out
}

// TestInspectArchiveRequiresCleanEntryNames is the regression test for a
// regular-file entry named "a/" being accepted as the file "a" (GNU tar
// extracts nothing for it), and for the other spellings path.Clean used to
// paper over.
func TestInspectArchiveRequiresCleanEntryNames(t *testing.T) {
	for _, spelled := range []string{"extra/", "./extra", "sub//extra", "sub/./extra", "extra/."} {
		t.Run(spelled, func(t *testing.T) {
			clean := strings.NewReplacer("//", "/", "/./", "/").Replace(strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(spelled, "./"), "/."), "/"))
			raw := rawPack(map[string]string{clean: spelled}, tarEntry{name: clean, body: "x"})
			wantInspectError(t, gzipBytes(t, raw, tarEnd), "unsafe tarball entry", "not a clean path")
			// The premise: under its clean name the very same pack is fine.
			if _, err := inspect(t, gzipBytes(t, rawPack(nil, tarEntry{name: clean, body: "x"}), tarEnd)); err != nil {
				t.Fatalf("baseline rejected: %v", err)
			}
		})
	}
}

// TestInspectArchiveRejectsBackslashNames: a backslash is a path separator
// on Windows, with or without a ".." next to it.
func TestInspectArchiveRejectsBackslashNames(t *testing.T) {
	for _, name := range []string{`a\b.txt`, `\abs.txt`, `sub\`} {
		wantInspectError(t, craftTarball(t, validEntries(tarEntry{name: name, body: "x"})), "unsafe tarball entry")
	}
}

// TestInspectArchiveRequiresEndOfArchiveMarker is the regression test for a
// tar stream that simply stops — at an entry boundary, after one zero block,
// or inside the last entry's padding — being accepted as a complete archive.
func TestInspectArchiveRequiresEndOfArchiveMarker(t *testing.T) {
	raw := rawValidPack()
	if len(raw)%512 != 0 || raw[len(raw)-1] != 0 {
		t.Fatal("the fixture's last entry has no padding to cut into")
	}
	wantInspectError(t, gzipBytes(t, raw), "truncated (no end-of-archive marker)")
	wantInspectError(t, gzipBytes(t, raw, make([]byte, 512)), "truncated (no end-of-archive marker)")
	wantInspectError(t, gzipBytes(t, raw[:len(raw)-100]), "truncated")
	wantInspectError(t, gzipBytes(t, raw[:len(raw)-1]), "truncated")
	wantInspectError(t, gzipBytes(t, raw, make([]byte, 1023)), "truncated")
	if _, err := inspect(t, gzipBytes(t, raw, make([]byte, 1024))); err != nil {
		t.Fatalf("with the marker: %v", err)
	}
}

// TestInspectArchiveBoundsTrailingPadding: zero padding after the marker is
// what tar implementations write, but not megabytes of it.
func TestInspectArchiveBoundsTrailingPadding(t *testing.T) {
	if _, err := inspect(t, gzipBytes(t, rawValidPack(), tarEnd, make([]byte, pack.MaxTarTrailerBytes))); err != nil {
		t.Fatalf("exactly the allowance: %v", err)
	}
	wantInspectError(t, gzipBytes(t, rawValidPack(), tarEnd, make([]byte, pack.MaxTarTrailerBytes+1)), "bytes of padding after the end-of-archive marker")
	wantInspectError(t, gzipBytes(t, rawValidPack(), tarEnd, make([]byte, 64<<20)), "bytes of padding after the end-of-archive marker")
}

// TestInspectArchiveUnpackedLimitIsInclusive pins the boundary of the
// unpacked-size limit: entries totalling exactly the limit fit, one byte
// more does not (whichever entry carries it).
func TestInspectArchiveUnpackedLimitIsInclusive(t *testing.T) {
	entries := validEntries(tarEntry{name: "a.txt", body: strings.Repeat("a", 100)})
	var total int64
	for _, e := range entries {
		total += int64(len(e.body))
	}
	tb := craftTarball(t, entries)
	if _, err := pack.ReadArchiveWithLimits(tb, total, 100); err != nil {
		t.Fatalf("entries totalling exactly the limit (%d): %v", total, err)
	}
	if _, err := pack.ReadArchiveWithLimits(tb, total-1, 100); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("unpacks to more than %d bytes", total-1)) {
		t.Fatalf("one byte over: err = %v", err)
	}
}

// checksumLine renders one CHECKSUMS.sha256 line for a file body.
func checksumLine(name, body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:]) + "  " + name + "\n"
}

// packWithChecksums hand-crafts a pack of two source files around the given
// CHECKSUMS.sha256.
func packWithChecksums(t *testing.T, checksums string) []byte {
	t.Helper()
	entries := validEntries(tarEntry{name: "a.txt", body: "a"})
	for i := range entries {
		if entries[i].name == "CHECKSUMS.sha256" {
			entries[i].body = checksums
		}
	}
	return craftTarball(t, entries)
}

// TestInspectArchiveChecksumsFormatIsExact: CHECKSUMS.sha256 is one
// well-formed line per file and nothing else.
func TestInspectArchiveChecksumsFormatIsExact(t *testing.T) {
	entry, a := checksumLine("mockly.yaml", "protocols: {}\n"), checksumLine("a.txt", "a")
	for name, sums := range map[string]string{
		"as built":         entry + a,
		"other order":      a + entry,
		"no final newline": entry + strings.TrimSuffix(a, "\n"),
	} {
		if _, err := inspect(t, packWithChecksums(t, sums)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	upper := strings.ToUpper(a[:64]) + a[64:]
	for name, tc := range map[string]struct{ sums, want string }{
		"duplicate line":         {entry + a + a, `lists "a.txt" more than once`},
		"duplicate of the first": {entry + a + entry, `lists "mockly.yaml" more than once`},
		"blank line between":     {entry + "\n" + a, "line 2 is blank"},
		"leading blank line":     {"\n" + entry + a, "line 1 is blank"},
		"trailing blank line":    {entry + a + "\n", "line 3 is blank"},
		"only blank lines":       {strings.Repeat("\n", 1000), "line 1 is blank"},
		"one space":              {entry + strings.Replace(a, "  ", " ", 1), "malformed CHECKSUMS.sha256 line 2"},
		"tab":                    {entry + strings.Replace(a, "  ", "\t", 1), "malformed CHECKSUMS.sha256 line 2"},
		"upper-case hex":         {entry + upper, "malformed CHECKSUMS.sha256 line 2"},
		"short digest":           {entry + a[1:], "malformed CHECKSUMS.sha256 line 2"},
		"long digest":            {entry + "0" + a, "malformed CHECKSUMS.sha256 line 2"},
		"not hex":                {entry + "g" + a[1:], "malformed CHECKSUMS.sha256 line 2"},
		"no name":                {entry + a[:66] + "\n" + a, "malformed CHECKSUMS.sha256 line 2"},
		"carriage returns":       {strings.ReplaceAll(entry+a, "\n", "\r\n"), "which is not in the pack"},
		"unknown file":           {entry + a + checksumLine("ghost.txt", "x"), `lists "ghost.txt", which is not in the pack`},
		"wrong digest":           {entry + checksumLine("a.txt", "b"), `checksum mismatch for "a.txt"`},
		"file not listed":        {entry, `file "a.txt" is not listed`},
		"name over the path cap": {entry + a + a[:66] + strings.Repeat("n", 256) + "\n", "malformed CHECKSUMS.sha256 line 3"},
	} {
		t.Run(name, func(t *testing.T) {
			wantInspectError(t, packWithChecksums(t, tc.sums), tc.want)
		})
	}
}

// longSegmentName is a file name archive/tar can only write with a PAX
// extended header: its last segment is over 100 bytes.
func longSegmentName(i int) string {
	return fmt.Sprintf("d/%s%05d.json", strings.Repeat("f", 100), i)
}

// TestExtendedHeaderAllowance pins the allowance for extended tar headers at
// its boundary, for the walker and for Build: 1024 files whose names need
// one fit (1 MiB at 1024 bytes each), 1025 do not — and Build says so by
// itself, before writing anything.
func TestExtendedHeaderAllowance(t *testing.T) {
	names := func(n int) []tarEntry {
		out := make([]tarEntry, n)
		for i := range out {
			out[i] = tarEntry{name: longSegmentName(i), body: "x"}
		}
		return out
	}
	most := pack.MaxTarHeaderBytes / 1024
	if _, err := inspect(t, formatTarball(t, tar.FormatPAX, validEntries(names(most)...))); err != nil {
		t.Fatalf("%d extended headers: %v", most, err)
	}
	wantInspectError(t, formatTarball(t, tar.FormatPAX, validEntries(names(most+1)...)), "bytes of extended tar headers")
	// Names that split into the plain header's prefix and name fields cost
	// nothing, however many there are.
	if _, err := inspect(t, formatTarball(t, tar.FormatPAX, validEntries(deepNames(2000)...))); err != nil {
		t.Fatalf("2000 long but splittable names: %v", err)
	}

	build := func(n int) error {
		src := t.TempDir()
		writeFile(t, filepath.Join(src, "pack.yaml"), "include: ['d/*']\n")
		writeFile(t, filepath.Join(src, "mockly.yaml"), "protocols:\n  http:\n    enabled: true\n    port: 8080\n")
		for _, e := range names(n) {
			writeFile(t, filepath.Join(src, e.name), "x")
		}
		out := filepath.Join(t.TempDir(), "p.tar.gz")
		_, err := pack.Build(src, mustRef(t, "reg.example/team/api:1.0.0"), pack.BuildOptions{OutputPath: out})
		if err != nil {
			if _, serr := os.Stat(out); serr == nil {
				t.Error("a refused build left a tarball behind")
			}
		}
		return err
	}
	if err := build(most); err != nil {
		t.Fatalf("Build with %d such names: %v", most, err)
	}
	if err := build(most + 1); err == nil || !strings.Contains(err.Error(), "1025 files have a path too long for a plain tar header") {
		t.Fatalf("Build with %d such names: err = %v", most+1, err)
	}
}

// TestBuildEnforcesMetadataLimits: the limits a registry and a client read
// info.json with apply when packing, so an author meets them then.
func TestBuildEnforcesMetadataLimits(t *testing.T) {
	build := func(mocks int) error {
		src := t.TempDir()
		var cfg strings.Builder
		cfg.WriteString("protocols:\n  http:\n    enabled: true\n    port: 8080\n    mocks:\n")
		for i := 0; i < mocks; i++ {
			fmt.Fprintf(&cfg, "      - {id: m%d, request: {method: GET, path: /p}, response: {status: 200}}\n", i)
		}
		writeFile(t, filepath.Join(src, "pack.yaml"), "description: d\n")
		writeFile(t, filepath.Join(src, "mockly.yaml"), cfg.String())
		_, err := pack.Build(src, mustRef(t, "reg.example/team/api:1.0.0"), pack.BuildOptions{DryRun: true})
		return err
	}
	if err := build(pack.MaxInfoMocks); err != nil {
		t.Fatalf("%d mocks: %v", pack.MaxInfoMocks, err)
	}
	err := build(pack.MaxInfoMocks + 1)
	if !errors.Is(err, pack.ErrInvalidPack) || !strings.Contains(err.Error(), "mocks has too many entries (more than 10000)") {
		t.Fatalf("%d mocks: err = %v", pack.MaxInfoMocks+1, err)
	}
}

// TestLayoutRefusesTheVersionOverTheIndexLimit: an index.json lists at most
// as many versions as a client reads; the next publish is the publisher's
// problem (ErrInvalidPack), and the full index is never "repaired" away.
func TestLayoutRefusesTheVersionOverTheIndexLimit(t *testing.T) {
	index := func(n int) string {
		var b strings.Builder
		b.WriteString(`{"schema_version":1,"name":"team/api","latest":"0.0.1","versions":[`)
		for i := 1; i <= n; i++ {
			if i > 1 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"tag":"0.0.%d","published_at":"2026-01-01T00:00:00Z","sha256":%q}`, i, strings.Repeat("a", 64))
		}
		b.WriteString("]}")
		return b.String()
	}
	ref := mustRef(t, "reg.example/team/api:1.0.0")
	for name, tc := range map[string]struct {
		versions int
		want     string
	}{
		"index at the limit":   {pack.MaxIndexVersions, "already has 10000 versions"},
		"index over the limit": {pack.MaxIndexVersions + 1, "lists more than 10000 versions"},
	} {
		t.Run(name, func(t *testing.T) {
			l := pack.Layout{Root: t.TempDir()}
			indexPath := filepath.Join(l.Root, "v1/packs/team/api/index.json")
			writeFile(t, indexPath, index(tc.versions))
			before := mustRead(t, indexPath)
			if len(before) > pack.MaxIndexBytes {
				t.Fatalf("the fixture index is %d bytes; this test is about the count", len(before))
			}
			_, err := l.Publish(ref, buildTarball(t, ref, "x"), time.Now())
			if !errors.Is(err, pack.ErrInvalidPack) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrInvalidPack containing %q", err, tc.want)
			}
			if mustRead(t, indexPath) != before {
				t.Fatal("the full index.json was rewritten")
			}
			if _, err := os.Stat(filepath.Join(l.Root, "v1/packs/team/api/1.0.0")); !os.IsNotExist(err) {
				t.Fatal("the refused version was stored")
			}
			if _, err := l.Reconcile("team", "api"); tc.versions > pack.MaxIndexVersions && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("Reconcile: err = %v", err)
			}
		})
	}
	// One under: the publish goes through.
	l := pack.Layout{Root: t.TempDir()}
	writeFile(t, filepath.Join(l.Root, "v1/packs/team/api/index.json"), index(pack.MaxIndexVersions-1))
	if _, err := l.Publish(ref, buildTarball(t, ref, "x"), time.Now()); err != nil {
		t.Fatalf("one under the limit: %v", err)
	}
}

// TestExtendedHeaderAllowanceIsExact: the allowance is a total, counted to
// the byte. Two 1024-byte extended headers fit 2048 bytes and not 1536,
// although either alone fits both.
func TestExtendedHeaderAllowanceIsExact(t *testing.T) {
	var raw []byte
	for i, e := range validEntries() {
		if i < 2 {
			raw = append(raw, paxHeaderBlock(100)...)
		}
		raw = append(raw, rawTarEntry(e.name, tar.TypeReg, int64(len(e.body)), []byte(e.body))...)
	}
	if n := len(paxHeaderBlock(100)); n != 1024 {
		t.Fatalf("the fixture's extended header is %d bytes, not 1024", n)
	}
	tb := gzipBytes(t, raw, tarEnd)
	for limit, ok := range map[int64]bool{2048: true, 2047: false, 1536: false, 1024: false, 1023: false, 0: false} {
		_, err := pack.InspectArchiveWithHeaderLimit(bytes.NewReader(tb), limit)
		if ok && err != nil {
			t.Errorf("allowance %d: %v", limit, err)
		}
		if !ok && (err == nil || !strings.Contains(err.Error(), "bytes of extended tar headers")) {
			t.Errorf("allowance %d: err = %v, want the extended-header limit", limit, err)
		}
	}
}
