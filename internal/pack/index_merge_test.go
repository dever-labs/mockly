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
	merged, _, err := pack.MergeIndex(local, upstream)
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
		m, _, err := pack.MergeIndex(tc[0], tc[1])
		if err != nil || m == nil {
			t.Fatalf("MergeIndex with a nil side: %v, %v", m, err)
		}
	}
	if m, _, _ := pack.MergeIndex(nil, nil); len(m.Versions) != 0 || m.Latest != "" {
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
		ix, _, err := pack.MergeIndex(local, upstream)
		done <- result{ix, err}
	}()
	select {
	case r := <-done:
		// Capped (see TestMergeIndexCap): over the limit on the local side
		// alone, the newest local versions are kept, and the highest stable
		// version of the whole merge (the upstream's 2.19999.0) with them.
		if r.err != nil || len(r.ix.Versions) != pack.MaxIndexVersions || r.ix.Latest != fmt.Sprintf("2.%d.0", n-1) || r.ix.Find(fmt.Sprintf("1.%d.0", pack.MaxIndexVersions-2)) == nil {
			t.Fatalf("merged %d versions, latest %q, err %v", len(r.ix.Versions), r.ix.Latest, r.err)
		}
		t.Logf("merged 2 x %d versions in %s", n, time.Since(start).Round(time.Millisecond))
	case <-time.After(20 * time.Second):
		t.Fatalf("merging 2 x %d versions took more than 20s: it is quadratic again", n)
	}
}

// TestMergeIndexCap: a merge never lists more versions than a client reads
// in an index. The oldest upstream-only versions are left out; every local
// (mirrored) version stays, however old, and "latest" is still the newest.
func TestMergeIndexCap(t *testing.T) {
	max := pack.MaxIndexVersions
	at := func(sec int) time.Time { return time.Unix(int64(sec), 0).UTC() }
	local := &pack.Index{SchemaVersion: pack.SchemaVersion, Name: "team/api", Versions: []pack.IndexVersion{
		{Tag: "0.0.1", PublishedAt: at(0), SHA256: "local-oldest"}, // older than anything upstream
		{Tag: "1.0.5", PublishedAt: at(6), SHA256: "local-collides"},
	}}
	upstream := &pack.Index{SchemaVersion: pack.SchemaVersion, Name: "team/api"}
	for i := range max {
		upstream.Versions = append(upstream.Versions, pack.IndexVersion{Tag: fmt.Sprintf("1.0.%d", i), PublishedAt: at(i + 1)})
	}
	merged, dropped, err := pack.MergeIndex(local, upstream)
	if err != nil {
		t.Fatal(err)
	}
	// max upstream + 1 local-only (1.0.5 collides) = max+1: one left out.
	if len(merged.Versions) != max || dropped != 1 {
		t.Fatalf("merged %d versions, dropped %d; want %d and 1", len(merged.Versions), dropped, max)
	}
	if merged.Find("0.0.1") == nil || merged.Find("1.0.5").SHA256 != "local-collides" {
		t.Fatal("a local version was left out of the merged index")
	}
	if merged.Find("1.0.0") != nil {
		t.Fatal("the oldest upstream-only version (1.0.0) is still listed")
	}
	if want := fmt.Sprintf("1.0.%d", max-1); merged.Latest != want {
		t.Fatalf("latest = %q, want %q", merged.Latest, want)
	}
	if len(upstream.Versions) != max || upstream.Versions[0].Tag != "1.0.0" {
		t.Fatal("MergeIndex modified its arguments")
	}
	// The result is one a client accepts.
	data, err := pack.MarshalIndex(merged)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pack.ParseIndex(data); err != nil {
		t.Fatalf("a client refuses the merged index: %v", err)
	}
}

// TestMergeIndexCapKeepsTheStableVersions: over the limit, prereleases are
// left out before any stable version, and the highest stable version never
// is, however old: "latest" and stable ranges resolve against the merged
// index as against the full list. (Dropping the oldest version first made
// a prerelease "latest" once a pack had a stable release followed by more
// release candidates than the limit.)
func TestMergeIndexCapKeepsTheStableVersions(t *testing.T) {
	max := pack.MaxIndexVersions
	at := func(sec int) time.Time { return time.Unix(int64(sec), 0).UTC() }
	resolve := func(t *testing.T, ix *pack.Index, tag string) string {
		t.Helper()
		got, err := pack.ResolveTag(pack.Reference{Namespace: "team", Name: "api", Tag: tag}, ix.Tags())
		if err != nil {
			t.Fatalf("resolving %q: %v", tag, err)
		}
		return got
	}

	t.Run("one stable, then a limit's worth of prereleases", func(t *testing.T) {
		upstream := &pack.Index{SchemaVersion: pack.SchemaVersion, Name: "team/api", Versions: []pack.IndexVersion{{Tag: "1.0.0", PublishedAt: at(0)}}}
		for i := range max {
			upstream.Versions = append(upstream.Versions, pack.IndexVersion{Tag: fmt.Sprintf("2.0.0-rc.%d", i), PublishedAt: at(i + 1)})
		}
		merged, dropped, err := pack.MergeIndex(nil, upstream)
		if err != nil {
			t.Fatal(err)
		}
		if len(merged.Versions) != max || dropped != 1 {
			t.Fatalf("merged %d, dropped %d; want %d and 1", len(merged.Versions), dropped, max)
		}
		if merged.Latest != "1.0.0" || merged.Find("2.0.0-rc.0") != nil {
			t.Fatalf("latest = %q, rc.0 listed = %v; want 1.0.0 and the oldest prerelease left out", merged.Latest, merged.Find("2.0.0-rc.0") != nil)
		}
		if got := resolve(t, merged, "^1.0.0"); got != "1.0.0" {
			t.Fatalf("^1.0.0 resolves to %q", got)
		}
	})

	t.Run("the highest stable version is the oldest", func(t *testing.T) {
		// 9.0.0 first, then a limit's worth of 1.0.x backports.
		upstream := &pack.Index{SchemaVersion: pack.SchemaVersion, Name: "team/api", Versions: []pack.IndexVersion{{Tag: "9.0.0", PublishedAt: at(0)}}}
		for i := range max {
			upstream.Versions = append(upstream.Versions, pack.IndexVersion{Tag: fmt.Sprintf("1.0.%d", i), PublishedAt: at(i + 1)})
		}
		merged, dropped, err := pack.MergeIndex(nil, upstream)
		if err != nil {
			t.Fatal(err)
		}
		if len(merged.Versions) != max || dropped != 1 {
			t.Fatalf("merged %d, dropped %d; want %d and 1", len(merged.Versions), dropped, max)
		}
		if merged.Latest != "9.0.0" || merged.Find("1.0.0") != nil {
			t.Fatalf("latest = %q, 1.0.0 listed = %v; want 9.0.0 kept and the oldest other version left out", merged.Latest, merged.Find("1.0.0") != nil)
		}
		if got := resolve(t, merged, "^1.0.0"); got != fmt.Sprintf("1.0.%d", max-1) {
			t.Fatalf("^1.0.0 resolves to %q", got)
		}
	})

	t.Run("prereleases go before older stable versions", func(t *testing.T) {
		upstream := &pack.Index{SchemaVersion: pack.SchemaVersion, Name: "team/api"}
		for i := range max - 2 {
			upstream.Versions = append(upstream.Versions, pack.IndexVersion{Tag: fmt.Sprintf("1.0.%d", i), PublishedAt: at(i)})
		}
		// Three prereleases, newer than every stable version: two must go.
		for i := range 3 {
			upstream.Versions = append(upstream.Versions, pack.IndexVersion{Tag: fmt.Sprintf("1.1.0-rc.%d", i), PublishedAt: at(max + i)})
		}
		upstream.Versions = append(upstream.Versions, pack.IndexVersion{Tag: "1.1.0", PublishedAt: at(2 * max)})
		merged, dropped, err := pack.MergeIndex(nil, upstream)
		if err != nil {
			t.Fatal(err)
		}
		if len(merged.Versions) != max || dropped != 2 {
			t.Fatalf("merged %d, dropped %d; want %d and 2", len(merged.Versions), dropped, max)
		}
		if merged.Find("1.0.0") == nil || merged.Find("1.1.0-rc.0") != nil || merged.Find("1.1.0-rc.1") != nil || merged.Find("1.1.0-rc.2") == nil {
			t.Fatalf("want the two oldest prereleases left out and every stable version kept: %v", merged.Tags()[:3])
		}
		if merged.Latest != "1.1.0" {
			t.Fatalf("latest = %q", merged.Latest)
		}
		if got := resolve(t, merged, "~1.0.0"); got != fmt.Sprintf("1.0.%d", max-3) {
			t.Fatalf("~1.0.0 resolves to %q", got)
		}
	})
}
