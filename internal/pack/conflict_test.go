package pack_test

import (
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/pack"
)

func TestCheckConflictsNone(t *testing.T) {
	local := pack.Footprint{"http": {{Port: 8080, Paths: []string{"/local"}}}}
	packs := []pack.PackFootprint{
		{Ref: "h/a:1", Footprint: pack.Footprint{"http": {{Port: 8080, Paths: []string{"/a"}}}}},    // same proto+port, different path: OK (merged)
		{Ref: "h/b:1", Footprint: pack.Footprint{"grpc": {{Port: 50051, Services: []string{"S"}}}}}, // different port: OK
	}
	if err := pack.CheckConflicts(local, packs); err != nil {
		t.Errorf("expected no conflict, got %v", err)
	}
}

// TestCheckConflictsLeavesPathsToTheMerge: the same path on a shared port is
// either a conflict or an id override, and a footprint can't tell which —
// the pre-check must not fail what the merge would accept. See
// TestMergeSurfaceConflicts for the check that does decide it.
func TestCheckConflictsLeavesPathsToTheMerge(t *testing.T) {
	shared := pack.Footprint{"http": {{Port: 8080, Paths: []string{"/shared"}}}}
	packs := []pack.PackFootprint{{Ref: "h/a:1", Footprint: shared}, {Ref: "h/b:1", Footprint: shared}}
	if err := pack.CheckConflicts(shared, packs); err != nil {
		t.Errorf("the pre-check judged a path overlap: %v", err)
	}
}

func TestCheckConflictsCrossProtocolPort(t *testing.T) {
	local := pack.Footprint{"http": {{Port: 8080, Paths: []string{"/x"}}}}
	packs := []pack.PackFootprint{
		{Ref: "h/g:1", Footprint: pack.Footprint{"grpc": {{Port: 8080, Services: []string{"S"}}}}},
	}
	err := pack.CheckConflicts(local, packs)
	if err == nil {
		t.Fatal("expected cross-protocol port bind conflict")
	}
	if !strings.Contains(err.Error(), "8080") || !strings.Contains(err.Error(), "h/g:1") {
		t.Errorf("error should name the port and the pack: %v", err)
	}
}

func TestCheckConflictsPortOffsetResolves(t *testing.T) {
	local := pack.Footprint{"http": {{Port: 8080, Paths: []string{"/x"}}}}
	packs := []pack.PackFootprint{
		// Would collide on 8080 (cross-protocol), but port_offset moves it to 8180.
		{Ref: "h/g:1", PortOffset: 100, Footprint: pack.Footprint{"grpc": {{Port: 8080, Services: []string{"S"}}}}},
	}
	if err := pack.CheckConflicts(local, packs); err != nil {
		t.Errorf("port_offset should resolve the conflict, got %v", err)
	}
}

func TestCheckConflictsBetweenTwoPacks(t *testing.T) {
	packs := []pack.PackFootprint{
		{Ref: "h/a:1", Footprint: pack.Footprint{"http": {{Port: 8080}}}},
		{Ref: "h/b:1", Footprint: pack.Footprint{"redis": {{Port: 8080}}}},
	}
	err := pack.CheckConflicts(pack.Footprint{}, packs)
	if err == nil {
		t.Fatal("expected conflict between two packs")
	}
	if !strings.Contains(err.Error(), "h/a:1") || !strings.Contains(err.Error(), "h/b:1") {
		t.Errorf("error should name both packs: %v", err)
	}
}

// TestCheckConflictsGraphQLSinglePath is the regression test for a
// path_prefix that silenced the pre-check for GraphQL without moving
// anything: the GraphQL server has one endpoint, so two sources on different
// paths can't both be served.
func TestCheckConflictsGraphQLSinglePath(t *testing.T) {
	gql := func(path string) pack.Footprint {
		return pack.Footprint{"graphql": {{Port: 4000, Paths: []string{path}}}}
	}
	one := func(prefix string, fp pack.Footprint) []pack.PackFootprint {
		return []pack.PackFootprint{{Ref: "h/a:1", PathPrefix: prefix, Footprint: fp}}
	}

	// The same endpoint is shared, like an HTTP port is.
	if err := pack.CheckConflicts(gql("/graphql"), one("", gql("/graphql"))); err != nil {
		t.Errorf("same path: %v", err)
	}
	// A pack that is the only GraphQL source can be moved.
	if err := pack.CheckConflicts(pack.Footprint{}, one("/api", gql("/graphql"))); err != nil {
		t.Errorf("only source, prefixed: %v", err)
	}
	// ... but not away from the endpoint the local config serves.
	err := pack.CheckConflicts(gql("/graphql"), one("/api", gql("/graphql")))
	if err == nil || !strings.Contains(err.Error(), "cannot be remapped") || !strings.Contains(err.Error(), "h/a:1") || !strings.Contains(err.Error(), "4000") {
		t.Errorf("prefixed vs local: err = %v", err)
	}
	// ... nor away from an earlier pack's.
	two := []pack.PackFootprint{
		{Ref: "h/a:1", Footprint: gql("/graphql")},
		{Ref: "h/b:1", PathPrefix: "/api", Footprint: gql("/graphql")},
	}
	if err := pack.CheckConflicts(pack.Footprint{}, two); err == nil || !strings.Contains(err.Error(), "h/a:1") || !strings.Contains(err.Error(), "h/b:1") {
		t.Errorf("prefixed vs earlier pack: err = %v", err)
	}
	// Two sources that simply use different paths.
	if err := pack.CheckConflicts(gql("/graphql"), one("", gql("/gql"))); err == nil || !strings.Contains(err.Error(), "single GraphQL endpoint") {
		t.Errorf("different paths: err = %v", err)
	}
}

// TestPortMismatchAdviceIsSomethingThatWorks is the regression test for the
// "use port_offset to line the ports up" advice, which is impossible to
// follow when the pack's port is the higher one: offsets can't be negative.
func TestPortMismatchAdviceIsSomethingThatWorks(t *testing.T) {
	redis := func(port int) pack.Footprint { return pack.Footprint{"redis": {{Port: port}}} }

	// The pack is below the local port: an offset on the pack does it, and
	// the message gives the number (on top of any offset it already has).
	err := pack.CheckConflicts(redis(6400), []pack.PackFootprint{{Ref: "h/a:1", Footprint: redis(6379), PortOffset: 1}})
	if err == nil || !strings.Contains(err.Error(), "set port_offset: 21 on h/a:1") {
		t.Errorf("pack below local: err = %v, want the offset that lines them up", err)
	}
	// The pack is above the local port: no offset can bring it down.
	err = pack.CheckConflicts(redis(6379), []pack.PackFootprint{{Ref: "h/a:1", Footprint: redis(6400)}})
	if err == nil || !strings.Contains(err.Error(), "cannot move a pack's ports down") || !strings.Contains(err.Error(), "protocols.redis.port in the local config to 6400") ||
		strings.Contains(err.Error(), "set port_offset") {
		t.Errorf("pack above local: err = %v, want advice to move the local port", err)
	}
	// Two packs, the later one above: raise the earlier pack instead.
	err = pack.CheckConflicts(pack.Footprint{}, []pack.PackFootprint{{Ref: "h/a:1", Footprint: redis(6379)}, {Ref: "h/b:1", Footprint: redis(6400)}})
	if err == nil || !strings.Contains(err.Error(), "raise the port_offset of h/a:1 by 21") {
		t.Errorf("later pack above earlier: err = %v, want advice to offset the earlier pack", err)
	}

	// The merge words it the same way.
	local := cfgYAML(t, "protocols:\n  redis:\n    enabled: true\n    port: 6379\n")
	p := packCfg(t, "a", "protocols:\n  redis:\n    enabled: true\n    port: 6400\n")
	if _, err := pack.MergePacks(local, []pack.PackConfig{p}); err == nil || !strings.Contains(err.Error(), "protocols.redis.port in the local config to 6400") {
		t.Errorf("merge, pack above local: err = %v", err)
	}
	local = cfgYAML(t, "protocols:\n  redis:\n    enabled: true\n    port: 6400\n")
	p = packCfg(t, "a", "protocols:\n  redis:\n    enabled: true\n    port: 6379\n")
	if _, err := pack.MergePacks(local, []pack.PackConfig{p}); err == nil || !strings.Contains(err.Error(), "set port_offset: 21 on reg.example/team/a:1.0.0") {
		t.Errorf("merge, pack below local: err = %v", err)
	}
}

// TestCheckConflictsPortOffsetOverflow: the pre-check already refuses an
// offset that pushes a port out of range, naming the pack and the protocol.
func TestCheckConflictsPortOffsetOverflow(t *testing.T) {
	err := pack.CheckConflicts(pack.Footprint{}, []pack.PackFootprint{{Ref: "h/a:1", PortOffset: 600, Footprint: pack.Footprint{"http": {{Port: 8080}, {Port: 65000}}}}})
	if err == nil || !strings.Contains(err.Error(), "h/a:1") || !strings.Contains(err.Error(), "http port 65000 to 65600") || !strings.Contains(err.Error(), "port_offset 600") {
		t.Fatalf("err = %v, want the overflowing port named", err)
	}
}

// TestCheckConflictsPassivePortRange: port_offset moves the FTP passive range
// along with the FTP port, which the pre-check could not see — an offset that
// pushes the range off the end of the port space was only reported after the
// pack had been downloaded.
func TestCheckConflictsPassivePortRange(t *testing.T) {
	ftp := pack.Footprint{"ftp": {{Port: 2121, PassivePorts: &pack.PortRange{From: 50000, To: 50999}}}}

	err := pack.CheckConflicts(pack.Footprint{}, []pack.PackFootprint{{Ref: "h/f:1", Footprint: ftp, PortOffset: 15536}})
	if err == nil {
		t.Fatal("an offset moving the passive range past port 65535 was accepted")
	}
	for _, want := range []string{"h/f:1", "ftp passive port range", "50000", "65536", "port_offset 15536"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to mention %q", err, want)
		}
	}
	if err := pack.CheckConflicts(pack.Footprint{}, []pack.PackFootprint{{Ref: "h/f:1", Footprint: ftp, PortOffset: 15535}}); err != nil {
		t.Errorf("an offset moving the range to start at 65535: %v", err)
	}

	// The FTP server takes the first free port of its range for each data
	// connection, so a server inside the range is not a bind conflict: the
	// default gRPC port lies in the default passive range.
	grpc := pack.Footprint{"grpc": {{Port: 50051}}}
	both := pack.Footprint{"grpc": grpc["grpc"], "ftp": ftp["ftp"]}
	for name, tc := range map[string]struct {
		local pack.Footprint
		packs []pack.PackFootprint
	}{
		"in one config":            {both, []pack.PackFootprint{{Ref: "h/a:1", Footprint: both}}},
		"pack server in local's":   {ftp, []pack.PackFootprint{{Ref: "h/g:1", Footprint: grpc}}},
		"local server in a pack's": {grpc, []pack.PackFootprint{{Ref: "h/f:1", Footprint: ftp}}},
		"two packs' ranges":        {pack.Footprint{}, []pack.PackFootprint{{Ref: "h/f:1", Footprint: ftp}, {Ref: "h/f:2", Footprint: ftp}}},
	} {
		if err := pack.CheckConflicts(tc.local, tc.packs); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A footprint's GraphQL endpoint with an empty path is at the default.
	gq := func(paths ...string) pack.Footprint { return pack.Footprint{"graphql": {{Port: 8081, Paths: paths}}} }
	if err := pack.CheckConflicts(gq("/graphql"), []pack.PackFootprint{{Ref: "h/q:1", Footprint: gq("")}, {Ref: "h/q:2", Footprint: gq()}}); err != nil {
		t.Errorf("default GraphQL path written three ways: %v", err)
	}
}
