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
	if err := pack.CheckConflicts(gql("/graphql"), one("", gql("/gql"))); err == nil || !strings.Contains(err.Error(), "single endpoint") || !strings.Contains(err.Error(), "port_offset") {
		t.Errorf("different paths: err = %v", err)
	}
}

// TestCheckConflictsExclusiveProtocols: for a protocol whose matching is not
// modelled, one server serves one source. The pre-check already refuses two
// sources on one port — before anything is downloaded — and lets the same
// protocol through on different ports, where each source gets its own server.
func TestCheckConflictsExclusiveProtocols(t *testing.T) {
	redis := func(port int) pack.Footprint { return pack.Footprint{"redis": {{Port: port}}} }

	err := pack.CheckConflicts(redis(6379), []pack.PackFootprint{{Ref: "h/a:1", Footprint: redis(6379)}})
	for _, want := range []string{"redis conflict on port 6379", "local config", "h/a:1", "one source only", "port_offset", "HTTP, WebSocket, gRPC, GraphQL and CoAP"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("local + pack on one port: err = %v, want it to mention %q", err, want)
		}
	}
	err = pack.CheckConflicts(pack.Footprint{}, []pack.PackFootprint{{Ref: "h/a:1", Footprint: redis(6379)}, {Ref: "h/b:1", Footprint: redis(6378), PortOffset: 1}})
	if err == nil || !strings.Contains(err.Error(), "h/a:1") || !strings.Contains(err.Error(), "h/b:1") {
		t.Fatalf("two packs on one port: err = %v", err)
	}
	// Following the advice works: another port, another server.
	if err := pack.CheckConflicts(redis(6379), []pack.PackFootprint{{Ref: "h/a:1", Footprint: redis(6379), PortOffset: 1}, {Ref: "h/b:1", Footprint: redis(6379), PortOffset: 2}}); err != nil {
		t.Fatalf("each source on its own port: %v", err)
	}
	// A protocol the pre-check has never heard of is exclusive too.
	novel := pack.Footprint{"quic-thing": {{Port: 9}}}
	if err := pack.CheckConflicts(novel, []pack.PackFootprint{{Ref: "h/a:1", Footprint: novel}}); err == nil {
		t.Fatal("an unknown protocol was shared between two sources")
	}
	// The five modelled protocols share a port.
	for _, proto := range pack.SharedProtocols() {
		fp := pack.Footprint{proto: {{Port: 7000}}}
		if err := pack.CheckConflicts(fp, []pack.PackFootprint{{Ref: "h/a:1", Footprint: fp}}); err != nil {
			t.Errorf("%s shared: %v", proto, err)
		}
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
		"in one config":            {both, []pack.PackFootprint{{Ref: "h/a:1", Footprint: both, PortOffset: 10}}},
		"pack server in local's":   {ftp, []pack.PackFootprint{{Ref: "h/g:1", Footprint: grpc}}},
		"local server in a pack's": {grpc, []pack.PackFootprint{{Ref: "h/f:1", Footprint: ftp}}},
		"two packs' ranges":        {pack.Footprint{}, []pack.PackFootprint{{Ref: "h/f:1", Footprint: ftp}, {Ref: "h/f:2", Footprint: ftp, PortOffset: 1}}},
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
