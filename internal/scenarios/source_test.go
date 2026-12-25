package scenarios_test

import (
	"reflect"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/scenarios"
)

// Scenarios are kept per source: a pack's scenario neither replaces a local
// one with the same id nor patches a mock of another source.
func TestStore_ScenariosArePerSource(t *testing.T) {
	s := scenarios.New([]config.Scenario{
		{ID: "outage", Name: "local", Patches: []config.MockPatch{{MockID: "pay", Status: 500}}},
		{ID: "outage", Source: "reg/acme/p", Name: "pack", Patches: []config.MockPatch{{MockID: "pay", Status: 503}}},
		{Source: "reg/acme/p", Name: "anonymous 1"},
		{Source: "reg/acme/q", Name: "anonymous 2"},
		{Name: "anonymous 3"},
	})
	if n := len(s.All()); n != 5 {
		t.Fatalf("%d scenarios stored, want 5 (ids must never merge entries)", n)
	}
	if sc, ok := s.Get("outage"); !ok || sc.Name != "local" {
		t.Fatalf("Get(outage) = %+v, %v", sc, ok)
	}
	if sc, ok := s.GetFrom("reg/acme/p", "outage"); !ok || sc.Name != "pack" {
		t.Fatalf("GetFrom(pack, outage) = %+v, %v", sc, ok)
	}

	// Only the pack's scenario is active: it patches the pack's mock only.
	if !s.ActivateFrom("reg/acme/p", "outage") {
		t.Fatal("ActivateFrom failed")
	}
	if p := s.PatchFor("", "pay"); p != nil {
		t.Fatalf("a pack scenario patched a local mock: %+v", p)
	}
	if p := s.PatchFor("reg/acme/q", "pay"); p != nil {
		t.Fatalf("a pack scenario patched another pack's mock: %+v", p)
	}
	if p := s.PatchFor("reg/acme/p", "pay"); p == nil || p.Status != 503 {
		t.Fatalf("the pack scenario does not patch its own mock: %+v", p)
	}
	if got := s.ActiveIDs(); !reflect.DeepEqual(got, []string{"reg/acme/p/outage"}) {
		t.Fatalf("ActiveIDs() = %v", got)
	}

	// A local scenario may patch any mock by id; with both active the local
	// one comes first, every time.
	s.Activate("outage")
	for i := 0; i < 50; i++ {
		if p := s.PatchFor("reg/acme/p", "pay"); p == nil || p.Status != 500 {
			t.Fatalf("run %d: patch = %+v, want the local scenario's (deterministically)", i, p)
		}
	}
	if got := s.ActiveIDs(); !reflect.DeepEqual(got, []string{"outage", "reg/acme/p/outage"}) {
		t.Fatalf("ActiveIDs() = %v", got)
	}
	s.DeactivateFrom("reg/acme/p", "outage")
	if got := s.ActiveIDs(); !reflect.DeepEqual(got, []string{"outage"}) {
		t.Fatalf("after DeactivateFrom: %v", got)
	}
	s.DeactivateAll()
	if got := s.ActiveIDs(); len(got) != 0 {
		t.Fatalf("after DeactivateAll: %v", got)
	}
	// Delete is for local scenarios only.
	if !s.Delete("outage") {
		t.Fatal("Delete(outage) = false")
	}
	if _, ok := s.GetFrom("reg/acme/p", "outage"); !ok {
		t.Fatal("deleting the local scenario removed the pack's")
	}
}
