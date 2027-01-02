package registry

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// writeProbeName is the one file the write probe creates (and removes) in
// the storage directory.
const writeProbeName = ".write-probe"

// readyCacheFor is how long one look at the storage directory answers
// /readyz, the storage gauges and the admission of uploads, so probes and
// scrapes (and a flood of publishes) can't be turned into a stream of disk
// writes.
var readyCacheFor = time.Second

// storageStatus is what one look at the storage directory found.
type storageStatus struct {
	// readErr is why the directory can't be read (nil if it can): reads —
	// the registry's public function — don't work.
	readErr error
	// writeErr is why a file can't be created in it (nil if one can).
	writeErr error
	// free and total are the bytes available to this process and the size
	// of the volume; spaceKnown is false where that can't be measured.
	free, total uint64
	spaceKnown  bool
	// lowSpace reports that free is below min_free_bytes.
	lowSpace bool
}

// acceptsPublishes reports whether a publish can be stored right now.
func (st storageStatus) acceptsPublishes() bool {
	return st.readErr == nil && st.writeErr == nil && !st.lowSpace
}

// storageProbe remembers the last storageStatus for readyCacheFor.
type storageProbe struct {
	mu     sync.Mutex
	at     time.Time
	status storageStatus
	probes atomic.Int64 // looks actually taken, for tests
}

// diskSpaceFn is diskSpace, replaceable by tests.
var diskSpaceFn = diskSpace

// expire makes the next storageStatus look again. Whatever wrote to the
// volume calls it, so that the free space the next upload is admitted
// against is not from before this one.
func (p *storageProbe) expire() {
	p.mu.Lock()
	p.at = time.Time{}
	p.mu.Unlock()
}

// storageStatus looks at the storage directory (give or take readyCacheFor).
func (s *Server) storageStatus() storageStatus {
	p := &s.probe
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.at.IsZero() || time.Since(p.at) >= readyCacheFor {
		p.status = s.probeStorage()
		p.at = time.Now()
		p.probes.Add(1)
	}
	return p.status
}

func (s *Server) probeStorage() storageStatus {
	var st storageStatus
	st.readErr = probeReadable(s.cfg.Storage)
	if s.lock == nil {
		st.writeErr = errNoStorageLock
	} else {
		st.writeErr = probeWritable(s.cfg.Storage)
	}
	st.free, st.total, st.spaceKnown = diskSpaceFn(s.cfg.Storage)
	if minFree := s.cfg.minFreeBytes(); st.spaceKnown && minFree > 0 && st.free < minFree {
		st.lowSpace = true
	}
	return st
}

// errNoStorageLock is why a server that started on storage it could not
// lock never writes to it.
var errNoStorageLock = errors.New("the server started without write access to its storage and holds no lock on it; restart it once the storage is writable")

// probeReadable proves dir can be listed.
func probeReadable(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // the configured storage directory
	if err != nil {
		return err
	}
	defer d.Close() //nolint:errcheck // read-only
	if _, err := d.Readdirnames(1); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// probeWritable proves a file can be created and written in dir. It uses
// one fixed name and always removes it, so nothing accumulates whatever
// happens (a probe file left by a crash is overwritten by the next probe).
func probeWritable(dir string) error {
	name := filepath.Join(dir, writeProbeName)
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // our own probe file
	if err != nil {
		return err
	}
	defer os.Remove(name) //nolint:errcheck // best-effort; the next probe reuses the name
	if _, err := f.Write([]byte{'\n'}); err != nil {
		f.Close() //nolint:errcheck,gosec // already failing
		return err
	}
	return f.Close()
}

// removeStaleProbes deletes write-probe files left by earlier versions
// (which used a random name per probe) or by a crash mid-probe.
func removeStaleProbes(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), writeProbeName) {
			os.Remove(filepath.Join(dir, e.Name())) //nolint:errcheck,gosec // best-effort
		}
	}
}

// storageUnusable reports whether err says the volume itself can't take
// writes — full, over quota or mounted read-only — as opposed to the
// directory being misconfigured (wrong owner, wrong path).
func storageUnusable(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EROFS) || errors.Is(err, syscall.EDQUOT)
}

// ── usage ───────────────────────────────────────────────────────────────

// errQuota is wrapped by every refusal of a publish for exceeding a storage
// quota.
var errQuota = errors.New("storage quota exceeded")

// usage tracks the size of the stored tarballs, in total and per namespace,
// so the byte quotas can be enforced without walking the storage directory.
// Space is reserved before a version is stored and either committed or
// released afterwards, so concurrent publishes can't overshoot a quota
// between them.
type usage struct {
	mu          sync.Mutex
	total       int64
	byNamespace map[string]int64
	maxTotal    int64 // 0: no cap
	maxPerNS    int64 // 0: no cap
	// reservations counts reserve calls, so a test can tell a look (fits)
	// from a reservation.
	reservations int
}

// load measures what is stored under root.
func (u *usage) load(root string) error {
	tarballs, err := filepath.Glob(filepath.Join(root, "v1", "packs", "*", "*", "*", pack.TarballName))
	if err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.total, u.byNamespace = 0, map[string]int64{}
	for _, p := range tarballs {
		fi, err := os.Stat(p)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		namespace := filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(p))))
		u.total += fi.Size()
		u.byNamespace[namespace] += fi.Size()
	}
	return nil
}

// reserve sets size bytes aside for a version about to be stored under
// namespace, or returns an error wrapping errQuota. The returned function
// must be called once the store is over: with true the bytes stay counted,
// with false they are given back.
func (u *usage) reserve(namespace string, size int64) (done func(stored bool), err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.checkLocked(namespace, size); err != nil {
		return nil, err
	}
	if u.byNamespace == nil {
		u.byNamespace = map[string]int64{}
	}
	u.reservations++
	u.total += size
	u.byNamespace[namespace] += size
	var once sync.Once
	return func(stored bool) {
		once.Do(func() {
			if stored {
				return
			}
			u.mu.Lock()
			defer u.mu.Unlock()
			u.total -= size
			u.byNamespace[namespace] -= size
		})
	}, nil
}

// fits reports, as an error wrapping errQuota, whether size more bytes
// would take namespace or the registry over its limit. It is a look, not a
// reservation: it sets nothing aside, so a look made at the same time as
// another publish's never counts that publish's bytes.
func (u *usage) fits(namespace string, size int64) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.checkLocked(namespace, size)
}

// checkLocked is fits with u.mu held.
func (u *usage) checkLocked(namespace string, size int64) error {
	if u.maxTotal > 0 && u.total+size > u.maxTotal {
		return fmt.Errorf("%w: the registry holds %d bytes of packs and this one (%d bytes) would take it over its %d-byte limit (max_storage_bytes)", errQuota, u.total, size, u.maxTotal)
	}
	if u.maxPerNS > 0 && u.byNamespace[namespace]+size > u.maxPerNS {
		return fmt.Errorf("%w: namespace %q holds %d bytes of packs and this one (%d bytes) would take it over the %d-byte limit per namespace (max_namespace_bytes)",
			errQuota, namespace, u.byNamespace[namespace], size, u.maxPerNS)
	}
	return nil
}

func (u *usage) totalBytes() int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.total
}

// ── search entries ──────────────────────────────────────────────────────

// summaryCache holds every stored pack's search entry in memory, sorted by
// name. It is built once, at startup, and from then on updated one pack at
// a time by whatever changed that pack (a publish that stored something, a
// mirror import) — never rebuilt from disk, so no client can make searches
// slow by publishing, and an unchanged re-publish costs nothing here.
// Nothing else writes the storage directory while the server holds its
// lock.
type summaryCache struct {
	mu       sync.Mutex // serialises writers
	items    atomic.Pointer[[]searchItem]
	versions atomic.Int64
	updates  atomic.Int64 // refreshes of one entry, for tests
}

type searchItem struct {
	summary pack.IndexSummary
	hay     string // lower-cased text the query terms are matched against
}

func newSearchItem(p pack.IndexSummary) searchItem {
	fields := append(append([]string{p.Name, p.Description, p.Owner}, p.Tags...), p.Protocols...)
	return searchItem{summary: p, hay: strings.ToLower(strings.Join(fields, " "))}
}

// load reads every pack's entry from storage.
func (c *summaryCache) load(layout pack.Layout) error {
	all, err := layout.Summaries()
	if err != nil {
		return err
	}
	items := make([]searchItem, len(all))
	var versions int64
	for i, p := range all {
		items[i] = newSearchItem(p)
		versions += int64(p.Versions)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items.Store(&items)
	c.versions.Store(versions)
	return nil
}

func (c *summaryCache) all() []searchItem {
	if p := c.items.Load(); p != nil {
		return *p
	}
	return nil
}

// find returns the entry of the pack called name ("namespace/name").
func (c *summaryCache) find(name string) (pack.IndexSummary, bool) {
	items := c.all()
	i := sort.Search(len(items), func(i int) bool { return items[i].summary.Name >= name })
	if i < len(items) && items[i].summary.Name == name {
		return items[i].summary, true
	}
	return pack.IndexSummary{}, false
}

// refresh re-reads one pack's entry from storage, after that pack changed.
func (c *summaryCache) refresh(layout pack.Layout, ref pack.Reference) {
	name := ref.Repository()
	fresh, ok := layout.Summary(ref.Namespace, ref.Name)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.updates.Add(1)
	old := c.all()
	i := sort.Search(len(old), func(i int) bool { return old[i].summary.Name >= name })
	present := i < len(old) && old[i].summary.Name == name
	items := make([]searchItem, 0, len(old)+1)
	items = append(items, old[:i]...)
	versions := c.versions.Load()
	if present {
		versions -= int64(old[i].summary.Versions)
	}
	if ok {
		fresh.Name = name
		items = append(items, newSearchItem(fresh))
		versions += int64(fresh.Versions)
	}
	if present {
		i++
	}
	items = append(items, old[i:]...)
	c.items.Store(&items)
	c.versions.Store(versions)
}
