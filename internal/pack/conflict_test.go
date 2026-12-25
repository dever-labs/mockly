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
