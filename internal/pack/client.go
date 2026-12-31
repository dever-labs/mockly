package pack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Size caps of the small JSON documents, as served by a registry and as
// bundled in a pack. The tarball cap is MaxTarballBytes. Build and
// Layout.Publish refuse to produce a manifest.json or info.json over its cap,
// so nothing gets published that can't be read. What each may contain is
// bounded as well, and where the numbers come from is worked out there: see
// decode.go.
const (
	maxIndexBytes    = 4 << 20
	maxManifestBytes = 256 << 10
	maxInfoBytes     = 2 << 20
)

// Timeouts for the phases of a registry request that have a natural bound.
// There is deliberately no overall per-request timeout: a 64 MiB tarball on a
// slow link legitimately takes minutes, so the total is bounded only by the
// caller's context, and a transfer that stops making progress is caught by
// the idle timeout instead.
const (
	dialTimeout           = 30 * time.Second
	tlsHandshakeTimeout   = 15 * time.Second
	responseHeaderTimeout = 60 * time.Second
	defaultIdleTimeout    = 60 * time.Second
)

// ErrNotFound is returned (wrapped) when the registry has no such pack or
// version.
var ErrNotFound = errors.New("not found")

// Client reads packs from registries over Mockly's index+tarball protocol.
// The registry to talk to is always the ref's own host; there is no registry
// list. The zero value is not usable; use NewClient.
type Client struct {
	HTTP *http.Client
	// BaseURL maps a registry host to its base URL (scheme://host). Defaults to
	// DefaultBaseURL; tests override it.
	BaseURL func(host string) string
	// Token returns a bearer token for host, or "" for anonymous access.
	// Defaults to ResolveToken (env var, then the stored session). The
	// Client asks once per host and remembers the answer for its lifetime,
	// so a credential helper runs once per command, not once per request; a
	// 401 for a remembered token makes it ask one more time (a short-lived
	// token may have expired) before giving up.
	Token func(ctx context.Context, host string) (string, error)
	// IdleTimeout aborts a transfer that makes no progress for this long —
	// no response body bytes arriving, or no request body bytes accepted by
	// the connection during an upload. Zero means the default (60s).
	IdleTimeout time.Duration
	// MinRate is the slowest a transfer may run, in bytes per second,
	// averaged over each RateWindow: a body that keeps moving — so the idle
	// timeout never fires — but at less than this is aborted, in either
	// direction (a download, or a publish's upload). Without it a peer
	// dripping one byte just inside the idle timeout could hold a transfer
	// open indefinitely (64 MiB at a byte a minute). Zero means the default
	// (DefaultMinRate, or $MOCKLY_REGISTRY_MIN_RATE when NewClient built the
	// client); negative disables the rule.
	//
	// See transferGuard for how the two rules fit together and what they
	// add up to.
	MinRate int64
	// RateWindow is the period MinRate is averaged over, and so also the
	// grace a transfer gets before the rule first applies. Zero means the
	// default: two minutes, or twice IdleTimeout if that is longer — a
	// window must be long enough that one pause the idle timeout allows
	// can't sink it. A window set shorter than that is honoured, and gives
	// up that guarantee.
	RateWindow time.Duration
	// MaxPublishAttempts is how many times a publish is sent while the
	// registry answers "try again later" (429, or 503 with Retry-After),
	// waiting as long as it asks in between. Zero means the default (6).
	MaxPublishAttempts int

	tokenMu   sync.Mutex
	tokens    map[string]string // host -> the token Token returned
	refreshed map[string]bool   // hosts already re-asked after a 401
}

// NewClient returns a Client whose HTTP client honours
// HTTP_PROXY/HTTPS_PROXY/NO_PROXY and bounds connecting, the TLS handshake
// and the wait for response headers. Downloads have no total time limit of
// their own (see IdleTimeout); pass a context with a deadline for one.
func NewClient() *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyFromEnvironment
	transport.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = tlsHandshakeTimeout
	transport.ResponseHeaderTimeout = responseHeaderTimeout
	return &Client{
		MinRate: minRateFromEnv(),
		HTTP: &http.Client{
			Transport: transport,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 10 {
					return errors.New("stopped after 10 redirects")
				}
				if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
					return fmt.Errorf("refusing redirect from https to %s", req.URL.Scheme)
				}
				// An upload is never redirected. net/http would replay the
				// request body — the pack being published — to wherever a
				// 307 or 308 points, on the say-so of whoever answered the
				// first request; dropping the token (below) doesn't keep
				// the pack itself from going there.
				if via[0].Method == http.MethodPut {
					return fmt.Errorf("the registry redirected the upload to %s://%s; an upload is not sent anywhere but the registry it was addressed to — publish to that registry by name if it is the right one",
						req.URL.Scheme, req.URL.Host)
				}
				// The token belongs to the registry the ref names and to
				// nothing else. net/http would still forward it to a
				// subdomain or to another port on the same host.
				if !sameOrigin(req.URL, via[0].URL) {
					req.Header.Del("Authorization")
				}
				return nil
			},
		},
		BaseURL: DefaultBaseURL,
		Token:   ResolveToken,
	}
}

// sameOrigin reports whether two URLs share scheme, host and (effective) port.
func sameOrigin(a, b *url.URL) bool {
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// errStalled is the cancellation cause set when a transfer makes no progress
// for the client's idle timeout.
var errStalled = errors.New("transfer stalled")

// ErrTooSlow is matched (errors.Is) by the error of a transfer that was
// aborted for running below the client's minimum rate.
var ErrTooSlow = errors.New("transfer too slow")

// Defaults of the minimum-throughput rule (see Client.MinRate). 16 KiB/s
// still lets the largest pack (64 MiB) through in a little over an hour.
const (
	DefaultMinRate    = 16 << 10
	defaultRateWindow = 120 * time.Second
	// minRateEnv overrides DefaultMinRate for clients built by NewClient: a
	// number of bytes per second, or 0 to disable the rule (for a link that
	// really is that slow).
	minRateEnv = "MOCKLY_REGISTRY_MIN_RATE"
)

// minRateFromEnv reads minRateEnv: 0 (use the default) when unset or
// unusable, negative when the rule is disabled.
func minRateFromEnv() int64 {
	v := strings.TrimSpace(os.Getenv(minRateEnv))
	if v == "" {
		return 0
	}
	n, err := strconv.ParseInt(v, 10, 64)
	switch {
	case err != nil || n < 0:
		Warning(fmt.Sprintf("ignoring %s=%q: expected a number of bytes per second (0 disables the minimum transfer rate)", minRateEnv, v))
		return 0
	case n == 0:
		return -1
	}
	return n
}

// slowError is the cancellation cause set when a transfer runs below the
// minimum rate.
type slowError struct {
	bytes   int64
	elapsed time.Duration
	minRate int64
}

func (e *slowError) Error() string {
	return fmt.Sprintf("%v: %d bytes in the last %s (%.0f B/s), below the minimum of %d B/s — the registry or the network is too slow; set %s to a lower number of bytes per second (0 disables the check) if that is expected",
		ErrTooSlow, e.bytes, e.elapsed.Round(time.Millisecond), float64(e.bytes)/e.elapsed.Seconds(), e.minRate, minRateEnv)
}

func (e *slowError) Is(target error) bool { return target == ErrTooSlow }

// transferGuard enforces the two rules that bound a transfer without
// capping its total time. Either cancels the request, which unblocks
// whatever read or write is pending. One guard serves one request: its
// upload and then its download.
//
// The idle timeout: no bytes at all for IdleTimeout (60s) ends the transfer.
// A pause shorter than that never does, by this rule.
//
// The minimum rate: time is cut into windows of RateWindow (120s). A window
// starts when the transfer starts, or when the previous window was judged;
// it is judged at the first read that completes once RateWindow has passed,
// and the transfer ends if the bytes of that window, divided by its actual
// length, are fewer than MinRate (16 KiB/s) per second. Nothing is judged
// before a window is over — a transfer that finishes inside its first
// window is never too slow — and a read that ends the body (or fails) is
// not judged at all: there is nothing left to hold open.
//
// How they compose. The window is at least twice the idle timeout so that
// one pause the idle rule tolerates can't decide a window by itself. With
// the defaults, the worst a single 59-second pause does to a window is
// leave 61 seconds of it for the 1920 KiB the whole window needs (16 KiB/s
// x 120s):
//
//	link        moved in the other 61s   needed   margin
//	100 KiB/s   6,100 KiB                1,920    3.2x
//	1 MiB/s     62,464 KiB               1,920    32x
//	31.5 KiB/s  1,921 KiB                1,920    1.0x  <- the slowest link a 59s pause can't trip
//
// (If the pause runs over the end of the window, the window is judged when
// it ends: on the 100 KiB/s link at 120-179 seconds, with 6,100-12,000 KiB
// against 1,920-2,864 needed.) So on any link of at least twice the minimum
// rate, a pause shorter than the idle timeout never ends a transfer, wherever
// it falls. What still does, by design, is a link that pauses for most of
// every window — two 59-second pauses in one 120-second window leave a
// 100 KiB/s link 200 KiB — which is the drip-feed the rule exists for.
//
// What it adds up to. Every judged window averaged at least MinRate, and an
// unjudged one lasts less than RateWindow + IdleTimeout (reads are never
// further apart than the idle timeout), so a body of n bytes is held open
// for at most
//
//	n/MinRate + RateWindow + IdleTimeout
//
// — 71 minutes 16 seconds for the largest tarball (64 MiB), 7 minutes
// 16 seconds for the largest index.json (4 MiB) — whatever the server does.
type transferGuard struct {
	cancel  context.CancelCauseFunc
	idle    time.Duration
	timer   *time.Timer // the idle timer; disarmed until a body is moving
	minRate int64       // <= 0: no minimum
	window  time.Duration
	now     func() time.Time
}

// newTransferGuard returns a guard that cancels through cancel. The caller
// must call stop when the request is over.
func (c *Client) newTransferGuard(cancel context.CancelCauseFunc) *transferGuard {
	g := &transferGuard{cancel: cancel, idle: c.IdleTimeout, minRate: c.MinRate, window: c.RateWindow, now: time.Now}
	if g.idle <= 0 {
		g.idle = defaultIdleTimeout
	}
	if g.minRate == 0 {
		g.minRate = DefaultMinRate
	}
	if g.window <= 0 {
		g.window = max(defaultRateWindow, 2*g.idle)
	}
	g.timer = time.AfterFunc(g.idle, func() { cancel(errStalled) })
	g.timer.Stop()
	return g
}

func (g *transferGuard) stop() { g.timer.Stop() }

// download wraps a response body and arms the idle timer: from here on
// bytes must keep arriving, and fast enough.
func (g *transferGuard) download(body io.Reader) io.Reader {
	g.timer.Reset(g.idle)
	return &guardedReader{g: g, r: body}
}

// upload wraps a request body. The transport only asks for the next chunk
// once the connection has taken the previous one, so each Read both proves
// progress and measures it; reaching the end of the body, or closing it,
// disarms the idle timer until the response body takes over.
func (g *transferGuard) upload(body io.ReadCloser) io.ReadCloser {
	return &guardedReader{g: g, r: body, c: body, upload: true}
}

// explain words a failed transfer: which rule cancelled it, if one did.
func (g *transferGuard) explain(ctx context.Context, doing, url string, err error) error {
	var slow *slowError
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errStalled):
		return fmt.Errorf("pack: %s %s: %w (no data for %s)", doing, url, errStalled, g.idle)
	case errors.As(cause, &slow):
		return fmt.Errorf("pack: %s %s: %w", doing, url, slow)
	}
	return fmt.Errorf("pack: %s %s: %w", doing, url, err)
}

// guardedReader is one direction of a guarded transfer.
type guardedReader struct {
	g      *transferGuard
	r      io.Reader
	c      io.Closer // for an upload
	upload bool

	winStart time.Time // start of the current rate window
	winBytes int64
}

func (gr *guardedReader) Read(p []byte) (int, error) {
	g := gr.g
	if g.minRate > 0 && gr.winStart.IsZero() {
		// The first window starts with the transfer, so the wait for the
		// first byte counts.
		gr.winStart = g.now()
	}
	n, err := gr.r.Read(p)
	switch {
	case gr.upload && err != nil:
		g.timer.Stop() // sent (or failed): nothing more to wait for here
	case gr.upload || n > 0:
		g.timer.Reset(g.idle)
	}
	if g.minRate > 0 && err == nil {
		gr.winBytes += int64(n)
		now := g.now()
		if elapsed := now.Sub(gr.winStart); elapsed >= g.window {
			if float64(gr.winBytes) < float64(g.minRate)*elapsed.Seconds() {
				slow := &slowError{bytes: gr.winBytes, elapsed: elapsed, minRate: g.minRate}
				g.cancel(slow)
				return n, slow
			}
			gr.winStart, gr.winBytes = now, 0
		}
	}
	return n, err
}

func (gr *guardedReader) Close() error {
	gr.g.timer.Stop()
	if gr.c == nil {
		return nil
	}
	return gr.c.Close()
}

// DefaultBaseURL uses https for every registry except loopback hosts
// (localhost, 127.0.0.0/8, ::1), which use plain http so a local test
// registry works without certificates — the same exception Docker makes.
func DefaultBaseURL(host string) string {
	if isLoopbackHost(host) {
		return "http://" + host
	}
	return "https://" + host
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// packURL builds /v1/packs/{namespace}/{name}/<parts...> on ref's registry.
func (c *Client) packURL(ref Reference, parts ...string) string {
	return c.BaseURL(ref.Host) + "/v1/packs/" + ref.Namespace + "/" + ref.Name + "/" + strings.Join(parts, "/")
}

// FetchIndex returns the pack's published version list.
func (c *Client) FetchIndex(ctx context.Context, ref Reference) (*Index, error) {
	data, err := c.get(ctx, ref, c.packURL(ref, IndexFileName), maxIndexBytes)
	if err != nil {
		return nil, err
	}
	return parseIndex(data)
}

// FetchManifest returns the served manifest.json for an exact tag, both parsed
// and as raw bytes (whose digest is what mockly.lock pins as
// manifest_integrity).
func (c *Client) FetchManifest(ctx context.Context, ref Reference, tag string) (*Manifest, []byte, error) {
	data, err := c.fetchManifestBytes(ctx, ref, tag)
	if err != nil {
		return nil, nil, err
	}
	m, err := parseServedManifest(ref, tag, data)
	if err != nil {
		return nil, nil, err
	}
	return m, data, nil
}

// fetchManifestBytes returns the served manifest.json for an exact tag
// without looking inside it, for a caller that has a digest to check the
// bytes against before anything parses them.
func (c *Client) fetchManifestBytes(ctx context.Context, ref Reference, tag string) ([]byte, error) {
	return c.get(ctx, ref, c.packURL(ref, tag, manifestFileName), maxManifestBytes)
}

// parseServedManifest parses a registry's manifest.json for ref:tag and
// requires it to be about that pack and to name a tarball.
func parseServedManifest(ref Reference, tag string, data []byte) (*Manifest, error) {
	m, err := parseManifest(data)
	if err != nil {
		return nil, err
	}
	if m.Name != ref.Repository() || m.Tag != tag {
		return nil, fmt.Errorf("pack: %s served a manifest for %s:%s when asked for %s:%s",
			ref.Host, m.Name, m.Tag, ref.Repository(), tag)
	}
	if m.Tarball == nil || m.Tarball.SHA256 == "" {
		return nil, fmt.Errorf("pack: manifest for %s:%s has no tarball digest", ref.RepositoryRef(), tag)
	}
	return m, nil
}

// FetchInfo returns the served info.json for an exact tag, parsed and raw.
func (c *Client) FetchInfo(ctx context.Context, ref Reference, tag string) (*Info, []byte, error) {
	data, err := c.get(ctx, ref, c.packURL(ref, tag, infoFileName), maxInfoBytes)
	if err != nil {
		return nil, nil, err
	}
	info, err := parseInfo(data)
	if err != nil {
		return nil, nil, err
	}
	if info.Name != ref.Repository() || info.Tag != tag {
		return nil, nil, fmt.Errorf("pack: %s served info for %s:%s when asked for %s:%s",
			ref.Host, info.Name, info.Tag, ref.Repository(), tag)
	}
	return info, data, nil
}

// DownloadTarball streams pack.tar.gz for an exact tag into w — never into
// memory — and returns its sha256 (hex) and size, computed as it arrives.
// The caller must compare the digest with the one it expects before trusting
// what was written; on error w may have received a partial tarball. The
// download is bounded by MaxTarballBytes, the idle timeout and the minimum
// rate.
func (c *Client) DownloadTarball(ctx context.Context, ref Reference, tag string, w io.Writer) (string, int64, error) {
	url := c.packURL(ref, tag, TarballName)
	h := sha256.New()
	counter := &countingWriter{}
	body, status, err := c.do(ctx, request{
		method: http.MethodGet, url: url, host: ref.Host, limit: MaxTarballBytes,
		sink: io.MultiWriter(w, h, counter),
	})
	if err != nil {
		return "", 0, err
	}
	switch status {
	case http.StatusOK:
		return hex.EncodeToString(h.Sum(nil)), counter.n, nil
	case http.StatusNotFound:
		return "", 0, fmt.Errorf("pack: %s: %w", url, ErrNotFound)
	default:
		return "", 0, statusError(url, ref.Host, status, body)
	}
}

// Publish uploads a built pack.tar.gz as ref (which must carry an exact tag)
// with PUT /v1/packs/{namespace}/{name}/{tag}. It returns the manifest the
// registry now serves, and whether this call created the version (false when
// identical bytes were already published — publishing is idempotent). A 409
// from the registry — different bytes for an existing tag, or a mirror
// refusing a name that belongs to its upstream — is an error matching
// ErrVersionExists that carries the registry's explanation.
func (c *Client) Publish(ctx context.Context, ref Reference, tarball []byte) (*Manifest, bool, error) {
	return c.publish(ctx, ref, int64(len(tarball)), func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(tarball)), nil
	})
}

// PublishFile is Publish for a tarball on disk, streamed from the file
// rather than read into memory. The upload has no total time limit — only
// the idle timeout, so a large pack on a slow link gets through and one that
// stops moving is given up on.
func (c *Client) PublishFile(ctx context.Context, ref Reference, path string) (*Manifest, bool, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, false, err
	}
	if fi.Size() > MaxTarballBytes {
		return nil, false, fmt.Errorf("pack: %s is %d bytes, over the %d-byte limit", path, fi.Size(), MaxTarballBytes)
	}
	return c.publish(ctx, ref, fi.Size(), func() (io.ReadCloser, error) {
		return os.Open(path) //nolint:gosec // the caller's tarball
	})
}

func (c *Client) publish(ctx context.Context, ref Reference, size int64, open func() (io.ReadCloser, error)) (*Manifest, bool, error) {
	if !ref.IsExact() {
		return nil, false, fmt.Errorf("pack: publish needs an exact version tag (host/namespace/name:1.2.3), got %q", ref)
	}
	url := c.packURL(ref, ref.Tag)
	attempts := c.MaxPublishAttempts
	if attempts <= 0 {
		attempts = defaultPublishAttempts
	}
	for attempt := 1; ; attempt++ {
		var header http.Header
		body, status, err := c.do(ctx, request{
			method: http.MethodPut, url: url, host: ref.Host, limit: maxManifestBytes,
			body: open, size: size, contentType: "application/gzip", header: &header,
		})
		if err != nil {
			return nil, false, err
		}
		switch status {
		case http.StatusOK, http.StatusCreated:
			m, err := parseManifest(body)
			if err != nil {
				return nil, false, err
			}
			return m, status == http.StatusCreated, nil
		case http.StatusConflict:
			return nil, false, &publishConflictError{ref: ref, detail: errorDetail(status, body)}
		}
		// "Not now": the registry has no upload slot free (429), or is
		// restarting (503 with Retry-After). Publishing is idempotent, so
		// waiting and sending it again is always safe.
		wait, retryable := retryAfter(status, header)
		if !retryable || attempt >= attempts {
			return nil, false, statusError(url, ref.Host, status, body)
		}
		Warning(fmt.Sprintf("%s is busy (%d %s); trying again in %s (attempt %d of %d)", ref.Host, status, errorDetail(status, body), wait, attempt+1, attempts))
		select {
		case <-ctx.Done():
			return nil, false, fmt.Errorf("pack: publishing %s: %w", ref, context.Cause(ctx))
		case <-time.After(wait):
		}
	}
}

// defaultPublishAttempts is how many times a publish is sent before a
// registry that keeps answering "not now" is given up on.
const defaultPublishAttempts = 6

// maxRetryWait caps how long one Retry-After is honoured for.
const maxRetryWait = 30 * time.Second

// retryAfter reports whether a response says "try again later" — 429, or a
// 503 that carries Retry-After — and for how long to wait first.
func retryAfter(status int, header http.Header) (time.Duration, bool) {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if status != http.StatusTooManyRequests && (status != http.StatusServiceUnavailable || value == "") {
		return 0, false
	}
	wait := 2 * time.Second
	if secs, err := strconv.Atoi(value); err == nil && secs >= 0 {
		wait = time.Duration(secs) * time.Second
	}
	return min(wait, maxRetryWait), true
}

// publishConflictError is a registry's 409 to a publish, worded by the registry.
type publishConflictError struct {
	ref    Reference
	detail string
}

func (e *publishConflictError) Error() string {
	return fmt.Sprintf("pack: %s refused %s: %s", e.ref.Host, e.ref, e.detail)
}

func (e *publishConflictError) Is(target error) bool { return target == ErrVersionExists }

// Identity is who a registry token belongs to and what it may publish.
type Identity struct {
	Name    string   `json:"name"`
	Publish []string `json:"publish,omitempty"`
	// Read is, on a private registry, the namespaces the token may read
	// besides those it may publish to; nil means every namespace and an
	// empty list only those it may publish to.
	Read []string `json:"read,omitzero"`
	// Expires is when the token stops being accepted; nil means never.
	Expires *time.Time `json:"expires,omitempty"`
	// Admin reports that the token may use the registry's administrative
	// operations.
	Admin bool `json:"admin,omitempty"`
}

// ErrNoWhoAmI means the registry has no /v1/auth/whoami endpoint (e.g. a
// static file host), so a token can't be checked up front.
var ErrNoWhoAmI = errors.New("registry does not support token verification")

// WhoAmI checks token against host's GET /v1/auth/whoami. An empty token uses
// the client's own token lookup.
func (c *Client) WhoAmI(ctx context.Context, host, token string) (*Identity, error) {
	url := c.BaseURL(host) + "/v1/auth/whoami"
	body, status, err := c.do(ctx, request{method: http.MethodGet, url: url, host: host, limit: maxManifestBytes, token: token})
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
		var id Identity
		if err := json.Unmarshal(body, &id); err != nil {
			return nil, fmt.Errorf("pack: parsing whoami from %s: %w", host, err)
		}
		return &id, nil
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return nil, ErrNoWhoAmI
	default:
		return nil, statusError(url, host, status, body)
	}
}

func (c *Client) get(ctx context.Context, ref Reference, url string, limit int64) ([]byte, error) {
	body, status, err := c.do(ctx, request{method: http.MethodGet, url: url, host: ref.Host, limit: limit})
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
		return body, nil
	case http.StatusNotFound:
		return nil, fmt.Errorf("pack: %s: %w", url, ErrNotFound)
	default:
		return nil, statusError(url, ref.Host, status, body)
	}
}

// request is one registry call.
type request struct {
	method, url string
	// host is the registry host whose token authenticates the call.
	host string
	// token, when set, is sent as-is instead of the host's resolved token.
	token string
	// body opens the request body (again for each attempt); nil for none.
	body        func() (io.ReadCloser, error)
	size        int64
	contentType string
	// limit caps the response body.
	limit int64
	// sink, when set, receives a 200 response's body instead of it being
	// returned.
	sink io.Writer
	// header, when set, receives the response's headers.
	header *http.Header
}

// resolveToken returns host's token, asking c.Token the first time only.
func (c *Client) resolveToken(ctx context.Context, host string) (string, error) {
	if c.Token == nil {
		return "", nil
	}
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if tok, ok := c.tokens[host]; ok {
		return tok, nil
	}
	tok, err := c.Token(ctx, host)
	if err != nil {
		return "", err
	}
	if c.tokens == nil {
		c.tokens = map[string]string{}
	}
	c.tokens[host] = tok
	return tok, nil
}

// refreshToken is called when the registry answered 401 to rejected, the
// remembered token for host. It asks c.Token again — once per host for the
// Client's lifetime — and reports whether a different token is now available.
func (c *Client) refreshToken(ctx context.Context, host, rejected string) (string, bool) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if cur := c.tokens[host]; cur != rejected {
		return cur, cur != "" // another request already refreshed it
	}
	if c.refreshed[host] {
		return "", false
	}
	if c.refreshed == nil {
		c.refreshed = map[string]bool{}
	}
	c.refreshed[host] = true
	tok, err := c.Token(ctx, host)
	if err != nil || tok == "" || tok == rejected {
		return "", false
	}
	c.tokens[host] = tok
	return tok, true
}

// do sends rq with the User-Agent and host's bearer token, and reads at most
// rq.limit bytes of the response body.
func (c *Client) do(ctx context.Context, rq request) ([]byte, int, error) {
	tok, resolved := rq.token, false
	if tok == "" {
		var err error
		if tok, err = c.resolveToken(ctx, rq.host); err != nil {
			return nil, 0, err
		}
		resolved = true
	}
	body, status, err := c.send(ctx, rq, tok)
	if err == nil && status == http.StatusUnauthorized && resolved && tok != "" {
		if fresh, ok := c.refreshToken(ctx, rq.host, tok); ok {
			return c.send(ctx, rq, fresh)
		}
	}
	return body, status, err
}

// send makes one attempt at rq. Both directions are subject to the idle
// timeout and the minimum rate, whatever the method: a publish whose upload stops moving and a
// download whose body stops arriving are both cancelled with errStalled.
func (c *Client) send(ctx context.Context, rq request, tok string) ([]byte, int, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// Disarmed until a body moves: the upload arms the idle timer once the
	// transport starts reading the request body, the download once the
	// response headers are in.
	g := c.newTransferGuard(cancel)
	defer g.stop()

	req, err := http.NewRequestWithContext(ctx, rq.method, rq.url, nil)
	if err != nil {
		return nil, 0, err
	}
	if rq.body != nil {
		open := func() (io.ReadCloser, error) {
			rc, err := rq.body()
			if err != nil {
				return nil, err
			}
			return g.upload(rc), nil
		}
		if req.Body, err = open(); err != nil {
			return nil, 0, err
		}
		req.GetBody = open // lets net/http replay the body across a 307/308
		req.ContentLength = rq.size
		req.Header.Set("Content-Type", rq.contentType)
		// Let the registry refuse (401, 403, 409, 413) before the body is
		// sent, rather than racing its answer against the upload.
		req.Header.Set("Expect", "100-continue")
	}
	req.Header.Set("User-Agent", "mockly")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	explain := func(doing string, err error) error {
		return g.explain(ctx, doing, req.URL.String(), err)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, 0, explain(req.Method, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if rq.header != nil {
		*rq.header = resp.Header
	}

	body := g.download(resp.Body)

	if rq.sink != nil && resp.StatusCode == http.StatusOK {
		n, err := io.Copy(rq.sink, io.LimitReader(body, rq.limit+1))
		if err != nil {
			return nil, 0, explain("reading", err)
		}
		if n > rq.limit {
			return nil, 0, fmt.Errorf("pack: %s is larger than the %d-byte limit", req.URL, rq.limit)
		}
		return nil, resp.StatusCode, nil
	}

	data, err := io.ReadAll(io.LimitReader(body, rq.limit+1))
	if err != nil {
		return nil, 0, explain("reading", err)
	}
	if int64(len(data)) > rq.limit {
		if resp.StatusCode != http.StatusOK {
			data = data[:rq.limit]
		} else {
			return nil, 0, fmt.Errorf("pack: %s is larger than the %d-byte limit", req.URL, rq.limit)
		}
	}
	return data, resp.StatusCode, nil
}

// StatusError is a registry's non-success answer to a request.
type StatusError struct {
	URL    string
	Host   string
	Status int
	// Detail is the registry's own {"error": "..."} message, or the status
	// text when it sent none.
	Detail string
}

// Error is actionable for the common cases: what to run for a 401, that
// the token (not its absence) is the problem for a 403, and that a 429, a
// 503 or a 507 is the registry's state rather than anything about the
// request.
func (e *StatusError) Error() string {
	switch e.Status {
	case http.StatusUnauthorized:
		return fmt.Sprintf("pack: %s: %d %s — %s requires authentication; run `mockly auth login %s` or set %s",
			e.URL, e.Status, e.Detail, e.Host, e.Host, TokenEnvVar(e.Host))
	case http.StatusForbidden:
		return fmt.Sprintf("pack: %s: %d %s — your %s token isn't allowed to do this", e.URL, e.Status, e.Detail, e.Host)
	case http.StatusTooManyRequests:
		return fmt.Sprintf("pack: %s: %d %s — %s is busy; try again in a moment", e.URL, e.Status, e.Detail, e.Host)
	case http.StatusInsufficientStorage:
		return fmt.Sprintf("pack: %s: %d %s — %s can't store this (out of space or over a quota); its operator has to make room", e.URL, e.Status, e.Detail, e.Host)
	case http.StatusServiceUnavailable:
		return fmt.Sprintf("pack: %s: %d %s — %s can't take this right now", e.URL, e.Status, e.Detail, e.Host)
	case http.StatusGone:
		return fmt.Sprintf("pack: %s: %d — removed from %s: %s", e.URL, e.Status, e.Host, e.Detail)
	case http.StatusBadRequest, http.StatusRequestTimeout, http.StatusRequestEntityTooLarge:
		return fmt.Sprintf("pack: %s: %s refused the request (%d): %s", e.URL, e.Host, e.Status, e.Detail)
	default:
		return fmt.Sprintf("pack: %s: unexpected status %d: %s", e.URL, e.Status, e.Detail)
	}
}

// errorDetail extracts the registry's {"error": "..."} message from a
// response body, falling back to the status text.
func errorDetail(status int, body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return e.Error
	}
	return http.StatusText(status)
}

// Is lets errors.Is match a 410 as ErrVersionRemoved.
func (e *StatusError) Is(target error) bool {
	return target == ErrVersionRemoved && e.Status == http.StatusGone
}

func statusError(url, host string, status int, body []byte) error {
	return &StatusError{URL: url, Host: host, Status: status, Detail: errorDetail(status, body)}
}
