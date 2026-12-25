package pack_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// TestMergeIndex: versions stored locally win a tag collision, the rest come
// from the upstream, and the result is in index order with "latest"
// resolved.
func TestMergeIndex(t *testing.T) {
	at := func(sec int64) time.Time { return time.Unix(sec, 0).UTC() }
	local := &pack.Index{SchemaVersion: pack.SchemaVersion, Name: "team/api", Versions: []pack.IndexVersion{
		{Tag: "1.1.0", PublishedAt: at(20), SHA256: "local-1.1.0"},
	}}
	upstream := &pack.Index{SchemaVersion: pack.SchemaVersion, Name: "team/api", Versions: []pack.IndexVersion{
		{Tag: "2.0.0-rc1", PublishedAt: at(40), SHA256: "up-2.0.0-rc1"},
		{Tag: "1.0.0", PublishedAt: at(10), SHA256: "up-1.0.0"},
		{Tag: "1.1.0", PublishedAt: at(25), SHA256: "up-1.1.0"},
		{Tag: "1.2.0", PublishedAt: at(30), SHA256: "up-1.2.0"},
	}}
	merged, err := pack.MergeIndex(local, upstream)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range merged.Versions {
		got = append(got, v.Tag+"="+v.SHA256)
	}
	if want := "1.0.0=up-1.0.0 1.1.0=local-1.1.0 1.2.0=up-1.2.0 2.0.0-rc1=up-2.0.0-rc1"; strings.Join(got, " ") != want {
		t.Fatalf("merged = %s\n   want %s", strings.Join(got, " "), want)
	}
	if merged.Latest != "1.2.0" || merged.Name != "team/api" || merged.SchemaVersion != pack.SchemaVersion {
		t.Fatalf("merged = %+v, want latest 1.2.0 (the highest stable version)", merged)
	}
	if len(local.Versions) != 1 || len(upstream.Versions) != 4 || upstream.Versions[0].Tag != "2.0.0-rc1" {
		t.Fatal("MergeIndex modified its arguments")
	}
	for _, tc := range [][2]*pack.Index{{nil, upstream}, {local, nil}, {nil, nil}} {
		m, err := pack.MergeIndex(tc[0], tc[1])
		if err != nil || m == nil {
			t.Fatalf("MergeIndex with a nil side: %v, %v", m, err)
		}
	}
	if m, _ := pack.MergeIndex(nil, nil); len(m.Versions) != 0 || m.Latest != "" {
		t.Fatalf("MergeIndex(nil, nil) = %+v", m)
	}
}

// TestMergeIndexScales is the regression test for the merge being quadratic
// (the whole index was re-sorted, and "latest" re-resolved, for every
// version added): 2.8 s per request for an upstream pack with 4000 versions.
// Twenty thousand versions on each side now merge in a fraction of a second;
// the quadratic version needs minutes.
func TestMergeIndexScales(t *testing.T) {
	const n = 20000
	mk := func(major int) *pack.Index {
		ix := &pack.Index{SchemaVersion: pack.SchemaVersion, Name: "team/api", Versions: make([]pack.IndexVersion, n)}
		for i := range n {
			ix.Versions[i] = pack.IndexVersion{Tag: fmt.Sprintf("%d.%d.0", major, i), PublishedAt: time.Unix(int64(n-i), 0).UTC()}
		}
		return ix
	}
	local, upstream := mk(1), mk(2)
	type result struct {
		ix  *pack.Index
		err error
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		ix, err := pack.MergeIndex(local, upstream)
		done <- result{ix, err}
	}()
	select {
	case r := <-done:
		if r.err != nil || len(r.ix.Versions) != 2*n || r.ix.Latest != fmt.Sprintf("2.%d.0", n-1) {
			t.Fatalf("merged %d versions, latest %q, err %v", len(r.ix.Versions), r.ix.Latest, r.err)
		}
		t.Logf("merged 2 x %d versions in %s", n, time.Since(start).Round(time.Millisecond))
	case <-time.After(20 * time.Second):
		t.Fatalf("merging 2 x %d versions took more than 20s: it is quadratic again", n)
	}
}
