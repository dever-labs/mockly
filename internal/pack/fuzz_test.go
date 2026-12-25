package pack_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"reflect"
	"runtime"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

// The fuzz targets below feed arbitrary bytes to everything that parses
// what a registry or a pack supplies, and hold each call to an allocation
// budget measured inside the target — the property the hostile-shape table
// (TestHostileInputsUseBoundedMemory) asserts for the shapes somebody
// thought of. Run one with, for example:
//
//	go test ./internal/pack -run '^$' -fuzz '^FuzzParseInfo$' -fuzztime 3m
//
// (For the walker targets add -fuzzminimizetime 3s: their inputs are several
// KiB, and the engine otherwise spends a minute minimising each new one.)
//
// Seed corpora are in testdata/fuzz.

// allocated returns the bytes fn allocated in total, calling it once — or
// twice, returning the smaller figure, if the first call came out over
// budget. Fuzz workers run one input at a time, but the figure is the whole
// process's: the fuzzing engine's own goroutines allocate too, now and then,
// and a real amplification shows up in every call.
func allocated(budget uint64, fn func()) uint64 {
	measure := func() uint64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	n := measure()
	if n > budget {
		n = min(n, measure())
	}
	return n
}

// walkerFuzzBudget bounds one InspectArchive call on a fuzz input. Inputs
// are small (the engine caps them around 1 MiB before decompression), so
// this is far above what a well-behaved walk needs and far below what any
// amplification would cost.
const walkerFuzzBudget = 32 << 20

func fuzzInspect(t *testing.T, tarball []byte) {
	var info *pack.ArchiveInfo
	var err error
	if n := allocated(walkerFuzzBudget, func() { info, err = pack.InspectArchive(bytes.NewReader(tarball)) }); n > walkerFuzzBudget {
		t.Fatalf("InspectArchive allocated %d bytes on a %d-byte input (budget %d)", n, len(tarball), walkerFuzzBudget)
	}
	if err != nil {
		return
	}
	// Whatever is accepted is a pack in every respect the rest of the code
	// relies on.
	if info.Manifest == nil || info.Info == nil || info.Tarball.SizeBytes != int64(len(tarball)) || info.Integrity() != pack.DigestBytes(tarball) {
		t.Fatalf("accepted with inconsistent results: %+v", info)
	}
	entrypoint := false
	for _, f := range info.Files {
		if err := pack.CheckPackPath(f.Name); err != nil {
			t.Fatalf("accepted the file name %q: %v", f.Name, err)
		}
		entrypoint = entrypoint || f.Name == info.Manifest.Entrypoint
	}
	if !entrypoint {
		t.Fatalf("accepted without its entrypoint %q", info.Manifest.Entrypoint)
	}
	again, err := pack.InspectArchive(bytes.NewReader(tarball))
	if err != nil || !reflect.DeepEqual(again.Files, info.Files) {
		t.Fatalf("a second walk disagrees: %v", err)
	}
}

// FuzzInspectArchiveTar fuzzes the walker with raw tar streams (gzipped by
// the target, so the fuzzer explores tar structure rather than fighting a
// CRC).
func FuzzInspectArchiveTar(f *testing.F) {
	valid := append(rawValidPack(), tarEnd...)
	f.Add(valid)
	f.Add(rawValidPack())
	f.Add(append(rawTarEntry("extra", tar.TypeSymlink, 0, nil), valid...))
	f.Add(append(paxHeaderBlock(300), valid...))
	f.Add(append(rawPack(nil, tarEntry{name: "fixtures/a.json", body: `{"a":1}`}), tarEnd...))
	f.Fuzz(func(t *testing.T, raw []byte) {
		var buf bytes.Buffer
		gz, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		gz.Write(raw) //nolint:errcheck // into memory
		gz.Close()    //nolint:errcheck // into memory
		fuzzInspect(t, buf.Bytes())
	})
}

// FuzzInspectArchiveGzip fuzzes the walker with raw tarball bytes: the gzip
// framing, trailers, and whatever decompresses out of garbage.
func FuzzInspectArchiveGzip(f *testing.F) {
	gz := func(chunks ...[]byte) []byte {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		for _, c := range chunks {
			w.Write(c) //nolint:errcheck // into memory
		}
		w.Close() //nolint:errcheck // into memory
		return buf.Bytes()
	}
	valid := gz(rawValidPack(), tarEnd)
	f.Add(valid)
	f.Add(valid[:len(valid)-4])
	f.Add(append(append([]byte(nil), valid...), valid...))
	f.Add(gz(make([]byte, 1<<20)))
	f.Add(gz(paxHeaderBlock(1<<20-64), paxHeaderBlock(1<<20-64), rawValidPack(), tarEnd))
	f.Add([]byte("not gzip"))
	f.Fuzz(func(t *testing.T, tarball []byte) {
		fuzzInspect(t, tarball)
	})
}

// docFuzzBudget is what reading a JSON document of n bytes may allocate: a
// small multiple of its size, plus the fixed cost of the error path. The
// multiple covers the worst honest-looking shape — `{}` array elements,
// three bytes each on the wire and one struct each in memory, which the
// element limits stop at a few thousand.
func docFuzzBudget(n int) uint64 { return uint64(8*n) + 1<<20 }

// fuzzDocument checks one strict reader against encoding/json: whatever the
// strict reader accepts, encoding/json reads as the same value (the strict
// reader only ever narrows what is accepted — it must never give a document
// a different meaning), within the allocation budget.
func fuzzDocument[T any](t *testing.T, data []byte, parse func([]byte) (*T, error), same func(a, b *T) bool) {
	var got *T
	var err error
	if n := allocated(docFuzzBudget(len(data)), func() { got, err = parse(data) }); n > docFuzzBudget(len(data)) {
		t.Fatalf("allocated %d bytes reading %d (budget %d)", n, len(data), docFuzzBudget(len(data)))
	}
	if err != nil {
		return
	}
	var want T
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatalf("accepted a document encoding/json rejects (%v): %q", err, data)
	}
	if !same(got, &want) {
		t.Fatalf("read %q as\n%+v\nbut encoding/json reads it as\n%+v", data, *got, want)
	}
}

func FuzzParseManifest(f *testing.F) {
	f.Add([]byte(fullManifestJSON))
	f.Add([]byte(okManifestJSON))
	f.Add([]byte(`{"schema_version":1,"name":"a/b","NAME":"x/y"}`))
	f.Add([]byte(`{"schema_version":1,"footprint":{"http":[{},{},{}],"x":null},"tarball":null,"future":[1,{"a":[]}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		fuzzDocument(t, data, pack.ParseManifest, func(a, b *pack.Manifest) bool {
			// A null or absent list and an empty one are the same footprint.
			return a.SchemaVersion == b.SchemaVersion && a.Name == b.Name && a.Tag == b.Tag && a.Entrypoint == b.Entrypoint &&
				a.MocklyMinVersion == b.MocklyMinVersion && reflect.DeepEqual(a.Tarball, b.Tarball) && sameFootprints(a.Footprint, b.Footprint)
		})
	})
}

func sameFootprints(a, b pack.Footprint) bool {
	if len(a) != len(b) {
		return false
	}
	for protocol, ea := range a {
		eb, ok := b[protocol]
		if !ok || len(ea) != len(eb) {
			return false
		}
		for i := range ea {
			if ea[i].Port != eb[i].Port || !sameStrings(ea[i].Paths, eb[i].Paths) || !sameStrings(ea[i].Services, eb[i].Services) {
				return false
			}
		}
	}
	return true
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func FuzzParseInfo(f *testing.F) {
	f.Add([]byte(fullInfoJSON))
	f.Add([]byte(okInfoJSON))
	f.Add([]byte(`{"schema_version":1,"mocks":[{},{},{}],"tags":null}`))
	f.Add([]byte(`{"schema_version":1,"description":"\"\\\/\b\f\n\r\t","x":{"y":[true,false,null,-1.5e+3]}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		fuzzDocument(t, data, pack.ParseInfo, func(a, b *pack.Info) bool {
			if a.SchemaVersion != b.SchemaVersion || a.Name != b.Name || a.Tag != b.Tag || a.Description != b.Description ||
				a.License != b.License || a.Owner != b.Owner || !sameStrings(a.Tags, b.Tags) || len(a.Mocks) != len(b.Mocks) {
				return false
			}
			for i := range a.Mocks {
				if a.Mocks[i] != b.Mocks[i] {
					return false
				}
			}
			return true
		})
	})
}

func FuzzParseIndex(f *testing.F) {
	f.Add([]byte(fullIndexJSON))
	f.Add([]byte(`{"schema_version":1,"name":"team/api","versions":[]}`))
	f.Add([]byte(`{"schema_version":1,"versions":[{},{"tag":"1.0.0","published_at":"2026-01-02T03:04:05Z"}],"latest":null}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		fuzzDocument(t, data, pack.ParseIndex, func(a, b *pack.Index) bool {
			if a.SchemaVersion != b.SchemaVersion || a.Name != b.Name || a.Latest != b.Latest || len(a.Versions) != len(b.Versions) {
				return false
			}
			for i := range a.Versions {
				va, vb := a.Versions[i], b.Versions[i]
				if va.Tag != vb.Tag || va.SHA256 != vb.SHA256 || !va.PublishedAt.Equal(vb.PublishedAt) {
					return false
				}
			}
			return true
		})
	})
}
