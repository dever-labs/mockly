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

func TestCheckConflictsPathOverlap(t *testing.T) {
	local := pack.Footprint{"http": {{Port: 8080, Paths: []string{"/shared"}}}}
	packs := []pack.PackFootprint{
		{Ref: "h/a:1", Footprint: pack.Footprint{"http": {{Port: 8080, Paths: []string{"/shared"}}}}},
	}
	err := pack.CheckConflicts(local, packs)
	if err == nil {
		t.Fatal("expected path overlap conflict")
	}
	if !strings.Contains(err.Error(), "/shared") || !strings.Contains(err.Error(), "h/a:1") {
		t.Errorf("error should name the path and pack: %v", err)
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
	if !strings.Contains(err.Error(), "8080") {
		t.Errorf("error should name the port: %v", err)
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

func TestCheckConflictsPathPrefixResolves(t *testing.T) {
	local := pack.Footprint{"http": {{Port: 8080, Paths: []string{"/orders"}}}}
	packs := []pack.PackFootprint{
		// Same path /orders on same port+proto -> would conflict; path_prefix
		// remaps the pack's path to /partner/orders.
		{Ref: "h/a:1", PathPrefix: "/partner", Footprint: pack.Footprint{"http": {{Port: 8080, Paths: []string{"/orders"}}}}},
	}
	if err := pack.CheckConflicts(local, packs); err != nil {
		t.Errorf("path_prefix should resolve the conflict, got %v", err)
	}
}

func TestCheckConflictsBetweenTwoPacks(t *testing.T) {
	local := pack.Footprint{}
	packs := []pack.PackFootprint{
		{Ref: "h/a:1", Footprint: pack.Footprint{"http": {{Port: 8080, Paths: []string{"/dup"}}}}},
		{Ref: "h/b:1", Footprint: pack.Footprint{"http": {{Port: 8080, Paths: []string{"/dup"}}}}},
	}
	err := pack.CheckConflicts(local, packs)
	if err == nil {
		t.Fatal("expected conflict between two packs")
	}
	if !strings.Contains(err.Error(), "h/a:1") || !strings.Contains(err.Error(), "h/b:1") {
		t.Errorf("error should name both packs: %v", err)
	}
}
