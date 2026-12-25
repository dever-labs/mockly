package registry

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Timings of the transfer rules. They are fields of the Server (set from
// these defaults) rather than constants so tests can shrink them.
const (
	// transferIdleTimeout is how long a transfer may go without moving a
	// byte — an upload without delivering one, a response without the client
	// accepting one — before it is cut off.
	transferIdleTimeout = 60 * time.Second
	// transferRateWindow is how long a transfer must have spent waiting for
	// the peer before the minimum rate is judged (and judged again).
	transferRateWindow = 30 * time.Second
	// readHeaderTimeout bounds the wait for a request's headers.
	readHeaderTimeout = 10 * time.Second
	// keepAliveTimeout is how long an idle keep-alive connection is kept.
	keepAliveTimeout = 2 * time.Minute
	// maxHeaderBytes caps a request's header block (request line included).
	maxHeaderBytes = 64 << 10
	// maxRequestTarget caps the request target (path and query) the API
	// looks at; nothing it serves needs more than a few hundred bytes.
	maxRequestTarget = 8 << 10
	// sendBufferBytes is the kernel send buffer asked for on every accepted
	// connection (Linux allots twice the figure). Left to auto-tune, the
	// buffer grows to megabytes, which is what a response to a client that
	// has stopped reading then pins in kernel memory — charged to the
	// container like any other — until the connection is dropped; and a
	// write into a buffer that large only returns once half of it has
	// drained, which is how often the transfer rules get to look at a slow
	// client. 128 KiB still carries a couple of megabytes a second over a
	// 100ms round trip.
	sendBufferBytes = 128 << 10
	// retryAfterBusy is the Retry-After (seconds) of a 429 or a
	// shutting-down 503.
	retryAfterBusy = "2"
)

// timings are the transfer rules in force for one Server.
type timings struct {
	idle       time.Duration
	rateWindow time.Duration
	minRate    int64 // bytes per second; 0: no minimum
	maxUpload  time.Duration
	// bodyWait is how long a request body that no handler reads (any body
	// but a publish's, and that of a publish refused up front) may take to
	// arrive before the connection is given up on.
	bodyWait time.Duration
}

// ── connection cap ──────────────────────────────────────────────────────

// limitListener caps the connections open at once on a listener. A
// connection over the cap is closed as soon as it is accepted, rather than
// left waiting in the kernel's backlog: the client finds out at once, and
// the accept loop keeps draining so the cap can't turn into a backlog that
// outlives the flood. (golang.org/x/net/netutil.LimitListener blocks
// instead, and x/net is not a direct dependency of this module.)
type limitListener struct {
	net.Listener
	max      int64
	open     atomic.Int64
	rejected func() // called for every connection turned away
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if n := l.open.Add(1); l.max > 0 && n > l.max {
			l.open.Add(-1)
			if l.rejected != nil {
				l.rejected()
			}
			c.Close() //nolint:errcheck,gosec // turned away
			continue
		}
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetWriteBuffer(sendBufferBytes)
		}
		return &limitConn{Conn: c, l: l}, nil
	}
}

// limitConn is a connection accepted through a limitListener. Besides
// giving its slot back when it is closed, it decides how it is closed.
//
// A connection the server has given up on — a write to it timed out, or a
// response on it was cut off for being too slow — is reset, not closed
// gracefully. A graceful close of a connection whose peer has stopped
// reading leaves everything already queued for it in the kernel's send
// buffer, where it stays (an "orphaned" socket, charged to the container's
// memory like any other) for as long as the kernel keeps trying to deliver
// it: minutes. A reset frees it at once. The decision has to be made here:
// net/http closes a connection as soon as a write on it fails, before any
// handler code runs again.
type limitConn struct {
	net.Conn
	l     *limitListener
	once  sync.Once
	reset atomic.Bool
}

func (c *limitConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil && errors.Is(err, os.ErrDeadlineExceeded) {
		c.reset.Store(true)
	}
	return n, err
}

func (c *limitConn) Close() error {
	c.once.Do(func() {
		c.l.open.Add(-1)
		if c.reset.Load() {
			if tc, ok := c.Conn.(*net.TCPConn); ok {
				_ = tc.SetLinger(0)
			}
		}
	})
	return c.Conn.Close()
}

// connKey is the context key under which Serve stores a request's
// connection.
type connKey struct{}

// resetOnClose marks the connection a request arrived on (see connKey) to
// be reset when the server lets go of it; see limitConn.
func resetOnClose(ctx context.Context) {
	c, _ := ctx.Value(connKey{}).(net.Conn)
	for c != nil {
		switch conn := c.(type) {
		case *limitConn:
			conn.reset.Store(true)
			return
		case interface{ NetConn() net.Conn }: // *tls.Conn
			c = conn.NetConn()
		default:
			return
		}
	}
}

// ── upload slots ────────────────────────────────────────────────────────

// uploadSlots bounds the publishes in progress: in total, and per token.
type uploadSlots struct {
	mu       sync.Mutex
	max      int // 0: no limit
	perToken int // 0: no limit
	inFlight int
	byToken  map[string]int
}

// acquire takes a slot for token and returns its release function, or
// reports which limit is exhausted ("" if a slot was taken).
func (u *uploadSlots) acquire(token string) (release func(), exhausted string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.perToken > 0 && u.byToken[token] >= u.perToken {
		return nil, "token"
	}
	if u.max > 0 && u.inFlight >= u.max {
		return nil, "server"
	}
	if u.byToken == nil {
		u.byToken = map[string]int{}
	}
	u.inFlight++
	u.byToken[token]++
	var once sync.Once
	return func() {
		once.Do(func() {
			u.mu.Lock()
			defer u.mu.Unlock()
			u.inFlight--
			if u.byToken[token]--; u.byToken[token] <= 0 {
				delete(u.byToken, token)
			}
		})
	}, ""
}

// ── uploads being received ──────────────────────────────────────────────

// errShuttingDown is the cause of an upload cut off because the server is
// stopping.
var errShuttingDown = errors.New("the registry is shutting down")

// receiving tracks the uploads whose bodies are being read, so a shutdown
// can cut them off at once instead of waiting out the slowest of them.
type receiving struct {
	mu      sync.Mutex
	closing bool
	active  map[*uploadBody]struct{}
}

// add registers b; it reports false if the server is already shutting down.
func (r *receiving) add(b *uploadBody) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing {
		return false
	}
	if r.active == nil {
		r.active = map[*uploadBody]struct{}{}
	}
	r.active[b] = struct{}{}
	return true
}

func (r *receiving) remove(b *uploadBody) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.active, b)
}

// shutdown refuses further uploads and interrupts the ones in progress. It
// returns how many it interrupted.
func (r *receiving) shutdown() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closing = true
	for b := range r.active {
		b.interrupt()
	}
	return len(r.active)
}

func (r *receiving) isClosing() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closing
}

// ── rate limit ──────────────────────────────────────────────────────────

// rateLimiter is a token bucket: rate events per second, with a burst of
// one second's worth (at least one).
type rateLimiter struct {
	mu     sync.Mutex
	rate   float64 // 0: no limit
	tokens float64
	last   time.Time
	now    func() time.Time
}

func newRateLimiter(rate float64, now func() time.Time) *rateLimiter {
	return &rateLimiter{rate: rate, tokens: max(rate, 1), now: now}
}

// allow takes one token, reporting false if there is none.
func (r *rateLimiter) allow() bool {
	if r.rate <= 0 {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if !r.last.IsZero() {
		r.tokens = min(max(r.rate, 1), r.tokens+now.Sub(r.last).Seconds()*r.rate)
	}
	r.last = now
	if r.tokens < 1 {
		return false
	}
	r.tokens--
	return true
}

// ── keyed mutex ─────────────────────────────────────────────────────────

// keyedMutex is one mutex per key, existing only while it is in use.
type keyedMutex struct {
	mu sync.Mutex
	m  map[string]*keyedEntry
}

type keyedEntry struct {
	mu   sync.Mutex
	refs int
}

// lock takes key's mutex and returns its unlock function.
func (k *keyedMutex) lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*keyedEntry{}
	}
	e := k.m[key]
	if e == nil {
		e = &keyedEntry{}
		k.m[key] = e
	}
	e.refs++
	k.mu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		if e.refs--; e.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}

// ── semaphore ───────────────────────────────────────────────────────────

// semaphore bounds concurrency; a nil semaphore doesn't.
type semaphore chan struct{}

func newSemaphore(n int) semaphore {
	if n <= 0 {
		return nil
	}
	return make(semaphore, n)
}

// acquire waits for a slot until ctx ends.
func (s semaphore) acquire(ctx context.Context) error {
	if s == nil {
		return nil
	}
	select {
	case s <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s semaphore) release() {
	if s != nil {
		<-s
	}
}
