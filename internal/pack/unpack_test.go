package pack_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// gzipTar gzips whatever write puts on the tar writer. The tar writer is
// deliberately never closed, so a test can leave an entry's declared size
// unfulfilled or append raw blocks.
func gzipTar(t *testing.T, write func(tw *tar.Writer, raw *gzip.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	write(tar.NewWriter(gz), gz)
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestReadArchiveRejectsOverflowingEntrySize is the regression test for a
// declared entry size that wrapped the running total negative and so slipped
// past the unpacked-size limit, after which the reader slurped the rest of the
// stream into memory.
func TestReadArchiveRejectsOverflowingEntrySize(t *testing.T) {
	tb := gzipTar(t, func(tw *tar.Writer, raw *gzip.Writer) {
		if err := tw.WriteHeader(&tar.Header{Name: "a", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("ab")); err != nil {
			t.Fatal(err)
		}
		if err := tw.WriteHeader(&tar.Header{Name: "b", Mode: 0o644, Size: math.MaxInt64 - 1, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		// Far less than declared, but enough to notice if it were all read.
		if _, err := raw.Write(make([]byte, 4<<20)); err != nil {
			t.Fatal(err)
		}
	})
	_, err := pack.ReadArchive(tb)
	if err == nil || !strings.Contains(err.Error(), "unpacks to more than") {
		t.Fatalf("err = %v, want the unpacked-size limit", err)
	}
}

func TestReadArchiveEnforcesUnpackedSizeLimit(t *testing.T) {
	// 600 bytes of sources fit a 1 KiB limit; 1200 do not, though each
	// individual entry does.
	fits := validEntries(tarEntry{name: "a.txt", body: strings.Repeat("a", 300)})
	if _, err := pack.ReadArchiveWithLimits(craftTarball(t, fits), 1024, 100); err != nil {
		t.Fatalf("under the limit: %v", err)
	}
	over := validEntries(
		tarEntry{name: "a.txt", body: strings.Repeat("a", 600)},
		tarEntry{name: "b.txt", body: strings.Repeat("b", 600)},
	)
	_, err := pack.ReadArchiveWithLimits(craftTarball(t, over), 1024, 100)
	if err == nil || !strings.Contains(err.Error(), "unpacks to more than 1024 bytes") {
		t.Fatalf("over the limit: err = %v", err)
	}

	// A single header declaring more than the real limit is refused without
	// reading its body.
	huge := gzipTar(t, func(tw *tar.Writer, _ *gzip.Writer) {
		if err := tw.WriteHeader(&tar.Header{Name: "a", Mode: 0o644, Size: 256<<20 + 1, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := pack.ReadArchive(huge); err == nil || !strings.Contains(err.Error(), "unpacks to more than") {
		t.Fatalf("declared over the default limit: err = %v", err)
	}
}

func TestReadArchiveEnforcesEntryCountLimit(t *testing.T) {
	extra := make([]tarEntry, 10)
	for i := range extra {
		extra[i] = tarEntry{name: fmt.Sprintf("f%d.txt", i), body: "x"}
	}
	entries := validEntries(extra...) // 3 metadata files + entrypoint + 10
	if _, err := pack.ReadArchiveWithLimits(craftTarball(t, entries), 1<<20, len(entries)); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	_, err := pack.ReadArchiveWithLimits(craftTarball(t, entries), 1<<20, len(entries)-1)
	if err == nil || !strings.Contains(err.Error(), "more than 13 entries") {
		t.Fatalf("over the limit: err = %v", err)
	}
}

// paxHeaderBlock hand-builds a PAX extended header ('x') entry carrying one
// comment record of roughly size bytes. archive/tar consumes such headers
// internally, so they never show up as entries.
func paxHeaderBlock(size int) []byte {
	record := func(payload string) string {
		// "<len> comment=<payload>\n", where len counts itself.
		n := len(" comment=") + len(payload) + 1
		l := n + len(fmt.Sprint(n))
		if len(fmt.Sprint(l)) != len(fmt.Sprint(n)) {
			l++
		}
		return fmt.Sprintf("%d comment=%s\n", l, payload)
	}
	body := record(strings.Repeat("x", size))

	hdr := make([]byte, 512)
	copy(hdr[0:], "PaxHeaders/x")
	copy(hdr[100:], "0000644\x00")
	copy(hdr[108:], "0000000\x00")
	copy(hdr[116:], "0000000\x00")
	copy(hdr[124:], fmt.Sprintf("%011o\x00", len(body)))
	copy(hdr[136:], "00000000000\x00")
	hdr[156] = tar.TypeXHeader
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

// TestReadArchiveCapsDecompressedStream covers what no header check can: tar
// metadata that is decompressed and discarded without ever becoming an entry.
func TestReadArchiveCapsDecompressedStream(t *testing.T) {
	tb := gzipTar(t, func(_ *tar.Writer, raw *gzip.Writer) {
		// 4 x ~512 KiB of extended headers, then nothing: well over the
		// stream cap of a 1 KiB / 2-entry limit (~1 MiB).
		for i := 0; i < 4; i++ {
			if _, err := raw.Write(paxHeaderBlock(512 << 10)); err != nil {
				t.Fatal(err)
			}
		}
	})
	_, err := pack.ReadArchiveWithLimits(tb, 1024, 2)
	if err == nil || !strings.Contains(err.Error(), "unpacks to more than") {
		t.Fatalf("err = %v, want the unpacked-size limit", err)
	}
}
