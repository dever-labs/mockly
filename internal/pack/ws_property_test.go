package pack

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dever-labs/mockly/internal/config"
)

// TestWebSocketOverlapCheckHasNoHoles is the property test for the WebSocket
// half of checkSurfaces, against the real router (chi) the WebSocket server
// routes with. For every pair of path patterns from two sources — a local
// one, which may be any pattern chi accepts, and a pack's, which must be a
// simple one; and two packs' — for which the check says "no conflict", there
// must be no request path that chi routes to both patterns. And putting the
// two on one router must not change which paths the first one is routed.
//
// The patterns are enumerated, not sampled: every combination of up to three
// segments drawn from literals, parameters, regex parameters, parameters
// glued to text and wildcards. The request paths are every path of up to
// four segments over the same texts (and the empty segment).
func TestWebSocketOverlapCheckHasNoHoles(t *testing.T) {
	texts := []string{"a", "b", "t", "at"}

	// Request paths.
	var paths []string
	var grow func(prefix string, depth int)
	grow = func(prefix string, depth int) {
		for _, seg := range append([]string{""}, texts...) {
			p := prefix + "/" + seg
			paths = append(paths, p)
			if depth > 1 {
				grow(p, depth-1)
			}
		}
	}
	grow("", 4)

	// Patterns: segs(i) lists what segment i can be.
	simple := func(i int) []string {
		return append(append([]string{}, texts...), fmt.Sprintf("{p%d}", i))
	}
	rich := func(i int) []string {
		return append(simple(i),
			fmt.Sprintf("{p%d:.+}", i), fmt.Sprintf("{p%d:.*}", i), fmt.Sprintf("{p%d:[a-z]+}", i), fmt.Sprintf("{p%d:a|b}", i),
			fmt.Sprintf("{p%d:.+}t", i), fmt.Sprintf("{p%d}t", i), fmt.Sprintf("a{p%d}", i), fmt.Sprintf("{p%d}{q%d}", i, i),
			fmt.Sprintf("{p%d:.+}/t", i))
	}
	enumerate := func(segs func(int) []string, tails []string) []string {
		out := []string{"/"}
		var build func(prefix string, i int)
		build = func(prefix string, i int) {
			for _, tail := range tails {
				out = append(out, prefix+tail)
			}
			if i == 3 {
				return
			}
			for _, seg := range segs(i) {
				out = append(out, prefix+"/"+seg)
				build(prefix+"/"+seg, i+1)
			}
		}
		build("", 0)
		return out
	}
	packPatterns := enumerate(simple, []string{"/*", "/"})
	localPatterns := enumerate(rich, []string{"/*", "/", "*", "/a*", "/{z}*"})

	type pattern struct {
		text    string
		shapes  []pathShape
		matches []uint64 // bitset over paths
	}
	noop := func(http.ResponseWriter, *http.Request) {}
	compile := func(texts []string, mustBeSimple bool) []pattern {
		var out []pattern
		seen := map[string]bool{}
		for _, text := range texts {
			if seen[text] || config.CheckWebSocketPath(text) != nil {
				continue
			}
			seen[text] = true
			if err := config.SimpleWebSocketPath(text); mustBeSimple && err != nil {
				t.Fatalf("generated pack pattern %q is not simple: %v", text, err)
			}
			r := chi.NewRouter()
			r.HandleFunc(text, noop)
			p := pattern{text: text, shapes: wsShapes(text), matches: make([]uint64, len(paths)/64+1)}
			for i, path := range paths {
				if r.Match(chi.NewRouteContext(), http.MethodGet, path) {
					p.matches[i/64] |= 1 << (i % 64)
				}
			}
			out = append(out, p)
		}
		return out
	}
	packs, locals := compile(packPatterns, true), compile(localPatterns, false)

	overlap := func(a, b pattern) bool {
		hit, _ := surfaceClaim{proto: "websocket", shapes: a.shapes}.overlap(surfaceClaim{proto: "websocket", shapes: b.shapes})
		return hit
	}
	common := func(a, b pattern) (string, bool) {
		for w := range a.matches {
			if both := a.matches[w] & b.matches[w]; both != 0 {
				for bit := 0; bit < 64; bit++ {
					if both&(1<<bit) != 0 {
						return paths[w*64+bit], true
					}
				}
			}
		}
		return "", false
	}

	pairs, cleared, holes, refusedHarmless, rerouted, routerChecks := 0, 0, 0, 0, 0, 0
	check := func(as, bs []pattern) {
		for ai, a := range as {
			for bi, b := range bs {
				pairs++
				path, meet := common(a, b)
				if overlap(a, b) {
					if !meet {
						refusedHarmless++
					}
					continue
				}
				cleared++
				if meet {
					holes++
					if holes <= 20 {
						t.Errorf("hole: %q and %q are cleared as not overlapping, but chi routes %q to both", a.text, b.text, path)
					}
					continue
				}
				// One router for both: every path of a still goes to a. chi
				// is deterministic per pattern pair, so a sample of the
				// cleared pairs covers the kinds of pair there are.
				if (ai*31+bi)%97 != 0 {
					continue
				}
				routerChecks++
				r := chi.NewRouter()
				r.HandleFunc(a.text, noop)
				r.HandleFunc(b.text, noop)
				for i, p := range paths {
					if a.matches[i/64]&(1<<(i%64)) == 0 {
						continue
					}
					rctx := chi.NewRouteContext()
					got := ""
					if r.Match(rctx, http.MethodGet, p) && len(rctx.RoutePatterns) > 0 {
						got = rctx.RoutePatterns[len(rctx.RoutePatterns)-1]
					}
					if got != a.text {
						rerouted++
						if rerouted <= 20 {
							t.Errorf("with %q on the same router, %q is no longer routed to %q but to %q", b.text, p, a.text, got)
						}
					}
				}
			}
		}
	}
	check(locals, packs) // local config vs pack
	check(packs, packs)  // pack vs pack
	t.Logf("%d local patterns, %d pack patterns, %d request paths; %d pairs: %d cleared as not overlapping with %d holes, %d refused that chi would in fact keep apart; %d cleared pairs put on one router, %d reroutes",
		len(locals), len(packs), len(paths), pairs, cleared, holes, refusedHarmless, routerChecks, rerouted)
	if cleared < 1000 {
		t.Fatalf("only %d pairs were cleared: the test no longer exercises the check", cleared)
	}
	// The generators must reach the cases the review found.
	for _, want := range []string{"/{p0:.+}t", "/a*", "/{z}*", "/{p0}/at"} {
		found := false
		for _, l := range locals {
			found = found || l.text == want
		}
		if !found {
			t.Errorf("the local patterns no longer include %q", want)
		}
	}
	if holes > 0 || rerouted > 0 {
		t.Fatalf("%d hole(s), %d reroute(s): the WebSocket overlap check is unsound", holes, rerouted)
	}
}
