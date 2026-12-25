package pack_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

func inspect(t *testing.T, tarball []byte) (*pack.ArchiveInfo, error) {
	t.Helper()
	return pack.InspectArchive(bytes.NewReader(tarball))
}

// wantInspectError requires InspectArchive to reject tarball with an error
// containing every one of wants.
func wantInspectError(t *testing.T, tarball []byte, wants ...string) {
	t.Helper()
	_, err := inspect(t, tarball)
	if err == nil {
		t.Fatalf("accepted; want an error containing %q", wants)
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to contain %q", err, want)
		}
	}
}

func TestInspectArchiveReportsFilesAndTarballDigest(t *testing.T) {
	tb := craftTarball(t, validEntries(tarEntry{name: "fixtures/a.json", body: `{"a":1}`}))
	info, err := inspect(t, tb)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(tb)
	if info.Tarball.SHA256 != hex.EncodeToString(sum[:]) || info.Tarball.SizeBytes != int64(len(tb)) {
		t.Fatalf("Tarball = %+v, want the digest and size of the %d bytes read", info.Tarball, len(tb))
	}
	if info.Integrity() != pack.DigestBytes(tb) {
		t.Fatalf("Integrity = %s", info.Integrity())
	}
	if info.Manifest.Entrypoint != "mockly.yaml" || info.Info.Name != "team/api" {
		t.Fatalf("metadata = %+v / %+v", info.Manifest, info.Info)
	}
	if !strings.Contains(string(info.ManifestRaw), `"entrypoint":"mockly.yaml"`) || !strings.Contains(string(info.Checksums), "  fixtures/a.json\n") {
		t.Fatalf("raw metadata not kept: %q / %q", info.ManifestRaw, info.Checksums)
	}
	fileSum := sha256.Sum256([]byte(`{"a":1}`))
	want := pack.ArchiveFile{Name: "fixtures/a.json", Size: 7, SHA256: hex.EncodeToString(fileSum[:])}
	if len(info.Files) != 2 || info.Files[0].Name != "mockly.yaml" || info.Files[1] != want {
		t.Fatalf("Files = %+v", info.Files)
	}
}

// TestInspectArchiveChecksumsInAnyOrder: CHECKSUMS.sha256 can sit anywhere in
// the tar, so files before it are hashed as they stream past and compared at
// the end.
func TestInspectArchiveChecksumsInAnyOrder(t *testing.T) {
	sources := []tarEntry{
		{name: "mockly.yaml", body: "protocols: {}\n"},
		{name: "before.txt", body: "before"},
		{name: "after.txt", body: "after"},
	}
	all := entriesWithChecksums(sources) // manifest, info, CHECKSUMS, sources...
	manifest, info, sums := all[0], all[1], all[2]
	orders := map[string][]tarEntry{
		"checksums first":  {sums, manifest, info, sources[0], sources[1], sources[2]},
		"checksums last":   {manifest, info, sources[0], sources[1], sources[2], sums},
		"checksums amid":   {sources[1], manifest, sources[0], sums, sources[2], info},
		"metadata at tail": {sources[2], sources[1], sources[0], sums, info, manifest},
	}
	for name, entries := range orders {
		t.Run(name, func(t *testing.T) {
			got, err := inspect(t, craftTarball(t, entries))
			if err != nil {
				t.Fatalf("valid archive rejected: %v", err)
			}
			if len(got.Files) != 3 {
				t.Fatalf("Files = %+v", got.Files)
			}
			// The same archive with one byte of a file changed — before or
			// after the checksums — must be caught.
			for _, victim := range []string{"before.txt", "after.txt"} {
				tampered := append([]tarEntry(nil), entries...)
				for i := range tampered {
					if tampered[i].name == victim {
						tampered[i].body = strings.ToUpper(tampered[i].body)
					}
				}
				wantInspectError(t, craftTarball(t, tampered), "checksum mismatch", victim)
			}
		})
	}
}

// rawTarEntry hand-builds one tar entry (ustar header block plus padded
// body), for shapes archive/tar's Writer refuses to produce.
func rawTarEntry(name string, typeflag byte, size int64, body []byte) []byte {
	hdr := make([]byte, 512)
	copy(hdr[0:], name)
	copy(hdr[100:], "0000644\x00")
	copy(hdr[108:], "0000000\x00")
	copy(hdr[116:], "0000000\x00")
	copy(hdr[124:], fmt.Sprintf("%011o\x00", size))
	copy(hdr[136:], "00000000000\x00")
	hdr[156] = typeflag
	copy(hdr[257:], "ustar\x0000")
	copy(hdr[148:], "        ")
	var sum int
	for _, b := range hdr {
		sum += int(b)
	}
	copy(hdr[148:], fmt.Sprintf("%06o\x00 ", sum))
	out := append(hdr, body...)
	if pad := len(body) % 512; pad != 0 {
		out = append(out, make([]byte, 512-pad)...)
	}
	return out
}

// rawValidPack returns the raw (uncompressed, unterminated) tar bytes of a
// valid pack whose only source file is the entrypoint.
func rawValidPack() []byte {
	var out []byte
	for _, e := range validEntries() {
		out = append(out, rawTarEntry(e.name, tar.TypeReg, int64(len(e.body)), []byte(e.body))...)
	}
	return out
}

func gzipBytes(t *testing.T, chunks ...[]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	for _, c := range chunks {
		if _, err := gz.Write(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

var tarEnd = make([]byte, 1024) // the end-of-archive marker: two zero blocks

func TestRawValidPackIsValid(t *testing.T) {
	if _, err := inspect(t, gzipBytes(t, rawValidPack(), tarEnd)); err != nil {
		t.Fatalf("the hand-built baseline pack is rejected: %v", err)
	}
}

// TestInspectArchiveRejectsNonRegularEntries asserts the specific error for
// each entry type, so the test can't pass because the entry merely happens
// to be missing from CHECKSUMS.sha256.
func TestInspectArchiveRejectsNonRegularEntries(t *testing.T) {
	for name, tc := range map[string]struct {
		typeflag byte
		size     int64
		body     string
		want     string
	}{
		"symlink":             {tar.TypeSymlink, 0, "", "a symbolic link"},
		"hard link":           {tar.TypeLink, 0, "", "a hard link"},
		"directory":           {tar.TypeDir, 0, "", "a directory"},
		"directory with data": {tar.TypeDir, 5, "hello", "a directory"},
		"fifo":                {tar.TypeFifo, 0, "", "a fifo"},
		"character device":    {tar.TypeChar, 0, "", "a character device"},
		"block device":        {tar.TypeBlock, 0, "", "a block device"},
		"old GNU sparse":      {tar.TypeGNUSparse, 0, "", "sparse"},
	} {
		t.Run(name, func(t *testing.T) {
			raw := append(rawValidPack(), rawTarEntry("extra", tc.typeflag, tc.size, []byte(tc.body))...)
			_, err := inspect(t, gzipBytes(t, raw, tarEnd))
			if err == nil {
				t.Fatal("accepted")
			}
			if tc.typeflag == tar.TypeGNUSparse {
				// archive/tar may refuse the malformed sparse header itself.
				if !strings.Contains(err.Error(), "sparse") && !strings.Contains(err.Error(), "invalid tar header") {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if !strings.Contains(err.Error(), `entry "extra" is not a regular file`) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want: entry \"extra\" is not a regular file (it is %s)", err, tc.want)
			}
		})
	}
}

// paxRecords renders PAX extended-header records ("<len> key=value\n").
func paxRecords(kv ...string) []byte {
	var out []byte
	for i := 0; i+1 < len(kv); i += 2 {
		rec := " " + kv[i] + "=" + kv[i+1] + "\n"
		n := len(rec) + len(fmt.Sprint(len(rec)))
		if len(fmt.Sprint(n)) != len(fmt.Sprint(len(rec))) {
			n++
		}
		out = append(out, fmt.Sprintf("%d%s", n, rec)...)
	}
	return out
}

// TestInspectArchiveRejectsPAXSparse is the regression test for a sparse
// entry expanding to its logical size without consuming any input: a ~600
// byte tarball unpacked to a 200 MiB file, sailing under the cap on the
// decompressed stream.
func TestInspectArchiveRejectsPAXSparse(t *testing.T) {
	const realSize = 200 << 20
	records := paxRecords(
		"GNU.sparse.major", "1",
		"GNU.sparse.minor", "0",
		"GNU.sparse.name", "big.bin",
		"GNU.sparse.realsize", fmt.Sprint(realSize),
	)
	sparseMap := []byte("0\n") // format 1.0: zero data fragments, so the file is one hole
	raw := rawValidPack()
	raw = append(raw, rawTarEntry("PaxHeaders/big.bin", tar.TypeXHeader, int64(len(records)), records)...)
	raw = append(raw, rawTarEntry("GNUSparseFile.0/big.bin", tar.TypeReg, 512, append(sparseMap, make([]byte, 510)...))...)
	tb := gzipBytes(t, raw, tarEnd)
	if len(tb) > 4096 {
		t.Fatalf("crafted tarball is %d bytes; expected a tiny one", len(tb))
	}

	// The premise: archive/tar really does present this as a 200 MiB
	// regular file.
	gz, err := gzip.NewReader(bytes.NewReader(tb))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	found := false
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("archive/tar rejects the crafted archive itself (%v); the test proves nothing", err)
		}
		if hdr.Name == "big.bin" {
			found = hdr.Typeflag == tar.TypeReg && hdr.Size == realSize
		}
	}
	if !found {
		t.Fatal("archive/tar did not expand the sparse entry; the test proves nothing")
	}

	wantInspectError(t, tb, "big.bin", "sparse file")
	// ReadArchive would have had to allocate the 200 MiB.
	if _, err := pack.ReadArchive(tb); err == nil || !strings.Contains(err.Error(), "sparse file") {
		t.Fatalf("ReadArchive: err = %v", err)
	}
}

// TestInspectArchiveRequiresCleanEnd is the regression test for everything
// after the tar end-of-archive marker and the gzip trailer being ignored.
func TestInspectArchiveRequiresCleanEnd(t *testing.T) {
	valid := gzipBytes(t, rawValidPack(), tarEnd)
	extraEntry := rawTarEntry("hidden.txt", tar.TypeReg, 6, []byte("hidden"))

	t.Run("zero padding after the end marker is fine", func(t *testing.T) {
		// GNU tar pads the archive to a multiple of its record size.
		if _, err := inspect(t, gzipBytes(t, rawValidPack(), tarEnd, make([]byte, 8192))); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("entries after the end marker", func(t *testing.T) {
		wantInspectError(t, gzipBytes(t, rawValidPack(), tarEnd, extraEntry, tarEnd), "after the end-of-archive marker")
	})
	t.Run("garbage after the end marker", func(t *testing.T) {
		wantInspectError(t, gzipBytes(t, rawValidPack(), tarEnd, []byte("garbage")), "after the end-of-archive marker")
	})
	t.Run("trailing garbage after the gzip stream", func(t *testing.T) {
		wantInspectError(t, append(append([]byte(nil), valid...), "garbage"...), "after the end of the gzip stream")
	})
	t.Run("a single trailing byte", func(t *testing.T) {
		wantInspectError(t, append(append([]byte(nil), valid...), 0), "after the end of the gzip stream")
	})
	t.Run("second gzip member", func(t *testing.T) {
		second := gzipBytes(t, extraEntry, tarEnd)
		wantInspectError(t, append(append([]byte(nil), valid...), second...), "after the end of the gzip stream")
	})
	t.Run("flipped CRC byte", func(t *testing.T) {
		bad := append([]byte(nil), valid...)
		bad[len(bad)-8] ^= 0x01 // gzip trailer: CRC32 (4 bytes), ISIZE (4 bytes)
		wantInspectError(t, bad, "gzip checksum mismatch")
	})
	t.Run("flipped length byte", func(t *testing.T) {
		bad := append([]byte(nil), valid...)
		bad[len(bad)-1] ^= 0x01
		wantInspectError(t, bad, "gzip checksum mismatch")
	})
	t.Run("truncated gzip stream", func(t *testing.T) {
		wantInspectError(t, valid[:len(valid)-9], "truncated")
	})
	t.Run("missing gzip trailer", func(t *testing.T) {
		wantInspectError(t, valid[:len(valid)-4], "truncated")
	})
}

func TestInspectArchiveNameHygiene(t *testing.T) {
	long := func(n int) string { return strings.Repeat("x", n) }
	deep := strings.Repeat("d/", 32) + "f"
	rejected := map[string]struct {
		names []string
		want  string
	}{
		"case-fold duplicate":         {[]string{"A.txt", "a.txt"}, "differ only in letter case"},
		"case-fold duplicate, nested": {[]string{"fixtures/Data.json", "fixtures/data.JSON"}, "differ only in letter case"},
		"file then directory":         {[]string{"a", "a/b"}, "both a file and a directory"},
		"directory then file":         {[]string{"a/b", "a"}, "both a file and a directory"},
		"file vs directory by case":   {[]string{"Fix", "fix/b"}, "both a file and a directory"},
		"directory case variants":     {[]string{"Fix/a", "fix/b"}, "directories"},
		"reserved CON":                {[]string{"CON"}, "reserved device name"},
		"reserved nul.txt":            {[]string{"nul.txt"}, "reserved device name"},
		"reserved COM1.tar.gz":        {[]string{"COM1.tar.gz"}, "reserved device name"},
		"reserved directory":          {[]string{"aux/readme.txt"}, "reserved device name"},
		"reserved nested lpt9":        {[]string{"fixtures/lpt9.json"}, "reserved device name"},
		"colon":                       {[]string{"a:b.txt"}, `it contains ':' (U+003A)`},
		"question mark":               {[]string{"what?.txt"}, `it contains '?'`},
		"space":                       {[]string{"a b.json"}, `it contains ' ' (U+0020)`},
		"trailing dot":                {[]string{"notes."}, "ends in a dot"},
		"trailing space":              {[]string{"notes "}, `it contains ' '`},
		"trailing dot in directory":   {[]string{"dir./a.txt"}, "ends in a dot"},
		"control character":           {[]string{"a\nb.txt"}, `it contains '\n' (U+000A)`},
		"invalid UTF-8":               {[]string{"a\xffb.txt"}, "U+FFFD"},
		"non-ASCII":                   {[]string{"stra\xc3\x9fe.txt"}, "U+00DF"},
		"tilde":                       {[]string{"MOCKLY~1.YAM"}, `it contains '~'`},
		"Manifest.json":               {[]string{"Manifest.json"}, "manifest.json only in letter case"},
		"INFO.JSON":                   {[]string{"INFO.JSON"}, "info.json only in letter case"},
		"checksums.sha256":            {[]string{"checksums.sha256"}, "CHECKSUMS.sha256 only in letter case"},
		"path too long":               {[]string{long(100) + "/" + long(100) + "/" + long(60)}, "over the 255-byte limit"},
		"segment too long":            {[]string{"a/" + long(129)}, "over the 128-byte limit"},
		"nested too deep":             {[]string{deep}, "nested more than 32 levels deep"},
	}
	for name, tc := range rejected {
		t.Run(name, func(t *testing.T) {
			var extra []tarEntry
			for _, n := range tc.names {
				extra = append(extra, tarEntry{name: n, body: "x"})
			}
			wantInspectError(t, craftTarball(t, validEntries(extra...)), tc.want)
		})
	}

	accepted := []string{
		"sub/manifest.json", "sub/Info.json", "docs/CHECKSUMS.SHA256", // only the pack root is special
		"fixtures/a_b.json", ".hidden", "a.b/c.d.e", "console.txt", "com10.txt", "nulls/x",
		"v1.2+build=3,final@host/-leading-dash.json", long(128), "p/" + long(126) + "/" + long(120),
		strings.Repeat("d/", 31) + "f",
	}
	var extra []tarEntry
	for _, n := range accepted {
		extra = append(extra, tarEntry{name: n, body: "x"})
	}
	if _, err := inspect(t, craftTarball(t, validEntries(extra...))); err != nil {
		t.Fatalf("legitimate names rejected: %v", err)
	}
}

// TestInspectArchiveRefusesOversizedMetadataBeforeReadingIt: a metadata entry
// whose header declares more than its cap is refused on the header alone —
// here the body isn't even in the stream.
func TestInspectArchiveRefusesOversizedMetadataBeforeReadingIt(t *testing.T) {
	for name, limit := range map[string]int64{"manifest.json": 256 << 10, "info.json": 2 << 20, "CHECKSUMS.sha256": 10000 * (64 + 2 + 255 + 1)} {
		t.Run(name, func(t *testing.T) {
			tb := gzipTar(t, func(tw *tar.Writer, _ *gzip.Writer) {
				if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: limit + 1, Typeflag: tar.TypeReg}); err != nil {
					t.Fatal(err)
				}
			})
			wantInspectError(t, tb, name, fmt.Sprintf("over the %d-byte limit", limit))
		})
	}
}

func TestInspectArchiveEnforcesCompressedSizeLimit(t *testing.T) {
	tb := craftTarball(t, validEntries())
	n := int64(len(tb))
	if _, err := pack.InspectArchiveWithLimits(bytes.NewReader(tb), n, 1<<20, 100); err != nil {
		t.Fatalf("exactly at the limit: %v", err)
	}
	_, err := pack.InspectArchiveWithLimits(bytes.NewReader(tb), n-1, 1<<20, 100)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("over the %d-byte limit", n-1)) {
		t.Fatalf("one byte over: err = %v", err)
	}
}

func TestInspectArchiveLimitsDirectories(t *testing.T) {
	// 6 entries allowed, so 6 directories: a seventh distinct directory is
	// refused even though the entry count is still fine.
	var extra []tarEntry
	for i := 0; i < 2; i++ {
		extra = append(extra, tarEntry{name: fmt.Sprintf("a%d/b/c/d/e", i), body: "x"})
	}
	_, err := pack.InspectArchiveWithLimits(bytes.NewReader(craftTarball(t, validEntries(extra...))), 1<<20, 1<<20, 6)
	if err == nil || !strings.Contains(err.Error(), "more than 6 directories") {
		t.Fatalf("err = %v", err)
	}
}
