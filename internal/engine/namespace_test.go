package engine_test

import (
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/state"
)

// A template rendered for one source (RequestContext.Namespace) shares no
// lasting state with another source's: state keys, seq counters and JWT
// signing keys are all per source.
func TestRender_LastingStateIsPerNamespace(t *testing.T) {
	store := state.New()
	engine.SetStore(store)
	t.Cleanup(func() { engine.SetStore(state.New()) })
	engine.ResetSequences()

	local := engine.RequestContext{}
	pack := engine.RequestContext{Namespace: "reg.example/acme/pay"}
	other := engine.RequestContext{Namespace: "reg.example/acme/other"}

	store.Set("session", "active")
	if got := engine.Render(`{{state_set "session" "gone"}}{{state "session"}}`, pack); got != "gone" {
		t.Fatalf("pack sees its own write: got %q", got)
	}
	if got, _ := engine.RenderErr(`{{state_set_ttl "session" "ttl" 60}}{{state "session"}}`, other); got != "ttl" {
		t.Fatalf("other pack sees its own write: got %q", got)
	}
	if v, _ := store.Get("session"); v != "active" {
		t.Fatalf("a pack template changed the local key: %q", v)
	}
	if got := engine.Render(`{{state "session"}}`, local); got != "active" {
		t.Fatalf("local template reads the local key: got %q", got)
	}
	if got := engine.Render(`{{state "session"}}`, pack); got != "gone" {
		t.Fatalf("pack key was changed by another source: got %q", got)
	}
	if got := store.Namespaces(); len(got) != 2 || got[0] != "reg.example/acme/other" || got[1] != "reg.example/acme/pay" {
		t.Fatalf("Namespaces() = %v", got)
	}

	// seq: each source counts on its own.
	const seq = `{{seq "n"}}`
	if a, b, c := engine.Render(seq, local), engine.Render(seq, pack), engine.Render(seq, local); a != "1" || b != "1" || c != "2" {
		t.Fatalf("seq is shared between sources: local %s, pack %s, local %s", a, b, c)
	}

	// JWT keys: the same kid is a different key per source.
	const jwks = `{{jwks_json "kid-1"}}`
	l1, p1 := engine.Render(jwks, local), engine.Render(jwks, pack)
	if !strings.Contains(l1, `"kid-1"`) || !strings.Contains(p1, `"kid-1"`) {
		t.Fatalf("jwks_json did not render: %q / %q", l1, p1)
	}
	if l1 == p1 {
		t.Fatal("a pack gets the local config's signing key for the same kid")
	}
	if l2 := engine.Render(jwks, local); l1 != l2 {
		t.Fatal("the local key is not stable")
	}
}

// A state: condition is read from the namespace of the mock's source.
func TestHTTPMatch_StateConditionIsPerSource(t *testing.T) {
	store := state.New()
	store.Set("session", "active")
	store.Namespace("p").Set("session", "gone")
	mocks := []config.HTTPMock{
		{ID: "pack-gated", Source: "p", Request: config.HTTPRequest{Method: "GET", Path: "/a"}, State: &config.StateCondition{Key: "session", Value: "active"}},
		{ID: "local-gated", Request: config.HTTPRequest{Method: "GET", Path: "/a"}, State: &config.StateCondition{Key: "session", Value: "active"}},
	}
	res, ok := engine.HTTPMatch(mocks, "GET", "/a", nil, nil, "", store)
	if !ok || res.MockID != "local-gated" || res.Index != 1 || res.Source != "" {
		t.Fatalf("got %+v, %v; want the local mock (index 1)", res, ok)
	}
	if !engine.MatchState(mocks[0].State, store, "") || engine.MatchState(mocks[0].State, store, "p") {
		t.Fatal("MatchState does not read the source's namespace")
	}
}
