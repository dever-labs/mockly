package state_test

import (
	"testing"

	"github.com/dever-labs/mockly/internal/state"
)

func TestStore_NamespacesAreSeparate(t *testing.T) {
	s := state.New()
	if s.Namespace("") != s {
		t.Fatal(`Namespace("") must be the store itself`)
	}
	s.Set("k", "local")
	s.Namespace("p").Set("k", "pack")
	if first, again := s.Namespace("p"), s.Namespace("p"); first != again {
		t.Fatal("a namespace must be stable")
	}
	if v, _ := s.Get("k"); v != "local" {
		t.Fatalf("local k = %q", v)
	}
	if v, _ := s.Namespace("p").Get("k"); v != "pack" {
		t.Fatalf("pack k = %q", v)
	}
	if _, ok := s.Namespace("q").Get("k"); ok {
		t.Fatal("namespace q sees a key it never set")
	}
	s.Reset() // local only
	if v, _ := s.Namespace("p").Get("k"); v != "pack" {
		t.Fatal("Reset of the local store cleared a namespace")
	}
	s.Set("k", "local")
	s.ResetAll()
	if len(s.All()) != 0 || len(s.Namespace("p").All()) != 0 {
		t.Fatal("ResetAll left entries behind")
	}
	if got := s.Namespaces(); len(got) != 2 || got[0] != "p" || got[1] != "q" {
		t.Fatalf("Namespaces() = %v", got)
	}
}
