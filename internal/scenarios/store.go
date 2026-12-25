// Package scenarios manages test scenarios and fault injection.
package scenarios

import (
	"fmt"
	"math/rand"
	"sort"
	"sync"
	"time"

	"github.com/dever-labs/mockly/internal/config"
)

// Store holds scenario definitions, tracks which are active, and manages the
// direct fault configuration used for chaos/latency injection.
type Store struct {
	mu          sync.RWMutex
	scenarios   map[string]config.Scenario
	active      map[string]bool
	direct      config.ProtocolFaults
	rng         *rand.Rand
	rateWindows map[string]*rateWindow // rate_limit fault sliding window, keyed by fault owner
}

// rateWindow tracks how many requests have been observed in the current
// trailing one-second window for a rate_limit fault.
type rateWindow struct {
	start time.Time
	count int
}

// key is where a scenario lives in the store: under its id alone for a local
// scenario — as before packs existed — and under source and id for a pack's
// (config.Scenario.Source), so that a pack's scenario can neither replace nor
// be mistaken for a local one, or another pack's, with the same id.
func key(source, id string) string {
	if source == "" {
		return id
	}
	return source + "\x00" + id
}

// QualifiedID is how a scenario is named where only one string is available
// (the "active" list of the management API): the id for a local scenario,
// "<pack>/<id>" for a pack's.
func QualifiedID(sc config.Scenario) string {
	if sc.Source == "" {
		return sc.ID
	}
	return sc.Source + "/" + sc.ID
}

// New creates a Store pre-loaded with the given scenario definitions.
// Scenarios without an id get one; no two of them ever share an entry.
func New(initial []config.Scenario) *Store {
	s := &Store{
		scenarios:   make(map[string]config.Scenario),
		active:      make(map[string]bool),
		rng:         rand.New(rand.NewSource(time.Now().UnixNano())), // #nosec G404 -- error rate RNG does not need crypto randomness
		rateWindows: make(map[string]*rateWindow),
	}
	for _, sc := range initial {
		if sc.ID == "" {
			sc.ID = s.freshID(sc.Source)
		}
		s.scenarios[key(sc.Source, sc.ID)] = sc
	}
	return s
}

// freshID returns an id no scenario of source has yet. Callers hold s.mu or
// own s exclusively.
func (s *Store) freshID(source string) string {
	for n := time.Now().UnixNano(); ; n++ {
		id := fmt.Sprintf("scenario-%d", n)
		if _, taken := s.scenarios[key(source, id)]; !taken {
			return id
		}
	}
}

// sorted returns the scenarios stored under keys, ordered by source (local
// first) and id.
func (s *Store) sorted(keys map[string]bool, all bool) []config.Scenario {
	out := make([]config.Scenario, 0, len(s.scenarios))
	for k, sc := range s.scenarios {
		if all || keys[k] {
			out = append(out, sc)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// All returns all defined scenarios: the local ones, then each pack's, by id.
func (s *Store) All() []config.Scenario {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sorted(nil, true)
}

// Get returns a local scenario by ID.
func (s *Store) Get(id string) (config.Scenario, bool) {
	return s.GetFrom("", id)
}

// GetFrom returns the scenario with the given id of one source ("" for the
// local config, else a pack).
func (s *Store) GetFrom(source, id string) (config.Scenario, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sc, ok := s.scenarios[key(source, id)]
	return sc, ok
}

// Set creates or replaces a scenario of its Source. Auto-assigns an ID if
// empty.
func (s *Store) Set(sc config.Scenario) config.Scenario {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sc.ID == "" {
		sc.ID = s.freshID(sc.Source)
	}
	s.scenarios[key(sc.Source, sc.ID)] = sc
	return sc
}

// Delete removes a local scenario (and deactivates it). Returns false if not
// found.
func (s *Store) Delete(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.scenarios[id]
	delete(s.scenarios, id)
	delete(s.active, id)
	return ok
}

// Activate marks a local scenario as active. Returns false if the scenario
// doesn't exist.
func (s *Store) Activate(id string) bool {
	return s.ActivateFrom("", id)
}

// ActivateFrom is Activate for a scenario of the given source.
func (s *Store) ActivateFrom(source, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key(source, id)
	if _, ok := s.scenarios[k]; !ok {
		return false
	}
	s.active[k] = true
	return true
}

// Deactivate removes a local scenario from the active set.
func (s *Store) Deactivate(id string) {
	s.DeactivateFrom("", id)
}

// DeactivateFrom is Deactivate for a scenario of the given source.
func (s *Store) DeactivateFrom(source, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, key(source, id))
}

// DeactivateAll empties the active set.
func (s *Store) DeactivateAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = make(map[string]bool)
}

// ActiveIDs names all currently active scenarios (see QualifiedID), in the
// order of ActiveScenarios.
func (s *Store) ActiveIDs() []string {
	active := s.ActiveScenarios()
	ids := make([]string, len(active))
	for i, sc := range active {
		ids[i] = QualifiedID(sc)
	}
	return ids
}

// ActiveScenarios returns all active scenario objects: the local ones, then
// each pack's, by id.
func (s *Store) ActiveScenarios() []config.Scenario {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sorted(s.active, false)
}

// PatchFor returns the active scenario patch that targets the mock with the
// given id of the given source ("" for a local mock, else the pack; see
// config.HTTPMock.Source), or nil.
//
// A local scenario may patch any mock by id. A pack's scenario only ever
// patches that pack's own mocks: a mock of another source with the same id
// is not its to change. If several active scenarios patch the mock, the
// first in the order of ActiveScenarios wins.
func (s *Store) PatchFor(source, mockID string) *config.MockPatch {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sc := range s.sorted(s.active, false) {
		if sc.Source != "" && sc.Source != source {
			continue
		}
		for i := range sc.Patches {
			if sc.Patches[i].MockID == mockID {
				cp := sc.Patches[i]
				return &cp
			}
		}
	}
	return nil
}

// SetDirectFaults replaces all direct protocol faults.
func (s *Store) SetDirectFaults(f config.ProtocolFaults) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.direct = f
}

// DirectFaults returns the current direct (non-scenario) fault config.
func (s *Store) DirectFaults() config.ProtocolFaults {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.direct
}

// ClearDirectFaults removes all direct faults.
func (s *Store) ClearDirectFaults() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.direct = config.ProtocolFaults{}
}

// RollFault returns true if a fault should apply to this particular request,
// based on the configured error_rate probability. A rate of 0 (or unset) means
// always apply; 1.0 also always applies.
func (s *Store) RollFault(rate float64) bool {
	if rate <= 0 || rate >= 1.0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rng.Float64() < rate
}

// ShouldFault returns true if a fault with the given error rate should apply.
func (s *Store) ShouldFault(rate float64) bool {
	return s.RollFault(rate)
}

// ResolveDelay picks the delay to apply for a fault/mock. If rng is non-nil
// and specifies a valid range (Max > 0), a uniform-random duration in
// [Min, Max] is returned (Min/Max swapped if given in the wrong order);
// otherwise the fixed duration is returned unchanged. This lets a single
// fixed delay (e.g. delay: 200ms) keep working exactly as before, while
// delay_range simulates jittery real-world latency instead of one constant
// value.
func (s *Store) ResolveDelay(fixed time.Duration, rng *config.DelayRange) time.Duration {
	if rng == nil || rng.Max.Duration <= 0 {
		return fixed
	}
	minD, maxD := rng.Min.Duration, rng.Max.Duration
	if maxD < minD {
		minD, maxD = maxD, minD
	}
	if maxD == minD {
		return minD
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return minD + time.Duration(s.rng.Int63n(int64(maxD-minD)))
}

// RateLimited reports whether a rate_limit fault should trigger for key
// (typically "http:global" for the direct/global fault, or
// "http:mock:<id>" for a per-mock fault), based on requests observed in the
// trailing one-second window. A requestsPerSecond of 0 or less disables
// rate limiting (always returns false).
func (s *Store) RateLimited(key string, requestsPerSecond int) bool {
	if requestsPerSecond <= 0 {
		return false
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.rateWindows[key]
	if !ok || now.Sub(w.start) >= time.Second {
		w = &rateWindow{start: now}
		s.rateWindows[key] = w
	}
	w.count++
	return w.count > requestsPerSecond
}
