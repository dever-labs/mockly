package registry

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// Hooks for the package's (external) tests: the timings that are constants
// in production, and counters that make "this did not touch the disk"
// observable.

// SetTransferRules replaces the transfer rules: the idle timeout, the window
// the minimum rate is judged over, the minimum rate (bytes per second, 0 for
// none) and the longest an upload may take (0 for no limit). Call it before
// the server handles requests.
func (s *Server) SetTransferRules(idle, rateWindow time.Duration, minRate int64, maxUpload time.Duration) {
	s.rules = timings{idle: idle, rateWindow: rateWindow, minRate: minRate, maxUpload: maxUpload, bodyWait: s.rules.bodyWait}
}

// SetBodyWait changes how long a request body no handler reads may take to
// arrive.
func (s *Server) SetBodyWait(d time.Duration) { s.rules.bodyWait = d }

// StoreUpload is storeUpload: validate and publish a staged upload whose
// digest and size were computed as it arrived.
func (s *Server) StoreUpload(ref pack.Reference, staged, digest string, size int64) ([]byte, bool, error) {
	manifest, existed, _, err := s.storeUpload(ref, staged, digest, size)
	return manifest, existed, err
}

// SetClock replaces the server's clock (publish times, the mirror's cache).
func (s *Server) SetClock(now func() time.Time) { s.now = now }

// SetReadyCacheFor changes how long one look at the storage directory is
// reused, and returns a function restoring the previous value.
func SetReadyCacheFor(d time.Duration) (restore func()) {
	old := readyCacheFor
	readyCacheFor = d
	return func() { readyCacheFor = old }
}

// StorageProbes is how many times the storage directory was actually looked
// at (as opposed to answered from the cached look).
func (s *Server) StorageProbes() int64 { return s.probe.probes.Load() }

// SummaryUpdates is how many times a pack's search entry was re-read from
// storage.
func (s *Server) SummaryUpdates() int64 { return s.summaries.updates.Load() }

// OpenConnections is the number of connections open on the main listener.
func (s *Server) OpenConnections() int64 {
	if l := s.listener.Load(); l != nil {
		return l.open.Load()
	}
	return 0
}

// ServeFile is the read path's file server, for testing what it does with
// paths the reference grammar would not let through.
func (s *Server) ServeFile(w http.ResponseWriter, r *http.Request, p string) {
	s.serveFile(w, r, p, "application/json")
}

// SetMirrorLimits changes the mirror's index cache capacity, how soon a
// failed upstream lookup is retried, and how many pulls run at once.
func (s *Server) SetMirrorLimits(cacheCap int, retryAfter time.Duration, pulls int) {
	s.mirror.cacheCap = cacheCap
	s.mirror.retryAfter = retryAfter
	s.mirror.pullSlots = newSemaphore(pulls)
}

// MirrorCached lists the pack names in the mirror's index cache, sorted.
func (s *Server) MirrorCached() []string {
	s.mirror.cacheMu.Lock()
	defer s.mirror.cacheMu.Unlock()
	out := make([]string, 0, len(s.mirror.cache))
	for k := range s.mirror.cache {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// MaxCachedIndexes and UpstreamRetryAfter are the production values of what
// SetMirrorLimits changes.
const (
	MaxCachedIndexes   = maxCachedIndexes
	UpstreamRetryAfter = upstreamRetryAfter
	MaxConcurrentPulls = maxConcurrentPulls
	MaxSearchLimit     = maxSearchLimit
	MaxRequestTarget   = maxRequestTarget
	MaxHeaderBytes     = maxHeaderBytes
	WriteProbeName     = writeProbeName
	TransferIdle       = transferIdleTimeout
)

// SanitizeIndex is sanitizeIndex.
func SanitizeIndex(ref pack.Reference, ix *pack.Index) (*pack.Index, int) {
	return sanitizeIndex(ref, ix)
}

// SameListenAddr is sameListenAddr.
func SameListenAddr(a, b string) (bool, error) { return sameListenAddr(a, b) }

// MirrorMerges is how many times the mirror merged and rendered an index
// (as opposed to serving one it had rendered before).
func (s *Server) MirrorMerges() int64 { return s.mirror.merges.Load() }

// LockPack takes the lock that serialises changes to one pack's stored
// state ("namespace/name") and returns its unlock function: a store of that
// pack waits for as long as a test holds it.
func (s *Server) LockPack(name string) (unlock func()) { return s.packs.lock(name) }

// SetDiskSpace replaces the measurement of the storage volume's free and
// total bytes, and returns a function restoring the real one.
func SetDiskSpace(fn func(dir string) (free, total uint64, ok bool)) (restore func()) {
	old := diskSpaceFn
	diskSpaceFn = fn
	return func() { diskSpaceFn = old }
}

// PollConfig is one look at the watched config files: a reload if their
// content changed.
func (s *Server) PollConfig() { s.pollConfig() }

// SetReloadInterval changes how often Serve looks at the watched config
// files. Call it before Serve.
func (s *Server) SetReloadInterval(d time.Duration) { s.reloadEvery = d }

// EarlyQuotaCheck is the storage and quota check made before a publish's
// body is read (refuseForStorage): the outcome label, "" to go ahead.
func (s *Server) EarlyQuotaCheck(ref pack.Reference, need int64) string {
	return s.refuseForStorage(httptest.NewRecorder(), ref, need)
}

// Reservations is how many times quota space was reserved.
func (s *Server) Reservations() int {
	s.usage.mu.Lock()
	defer s.usage.mu.Unlock()
	return s.usage.reservations
}

// ReserveQuota is the reservation made when a version is stored.
func (s *Server) ReserveQuota(namespace string, size int64) (done func(stored bool), err error) {
	return s.usage.reserve(namespace, size)
}
