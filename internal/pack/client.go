package pack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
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
	// Defaults to TokenFromEnv.
	Token func(host string) string
	// IdleTimeout aborts a transfer when no body bytes move for this long.
	// Zero means the default (60s).
	IdleTimeout time.Duration
	// MinRate is the slowest a transfer may run, in bytes per second,
	// averaged over each RateWindow: a body that keeps moving — so the idle
	// timeout never fires — but at less than this is aborted. Without it a
	// server dripping one byte just inside the idle timeout could hold a
	// download open indefinitely (64 MiB at a byte a minute). Zero means the
	// default (DefaultMinRate, or $MOCKLY_REGISTRY_MIN_RATE when NewClient
	// built the client); negative disables the rule.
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
		Token:   TokenFromEnv,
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

// DownloadTarball streams pack.tar.gz for an exact tag into w — never into
// memory — and returns its sha256 (hex) and size, computed as it arrives.
// The caller must compare the digest with the one it expects before trusting
// what was written; on error w may have received a partial tarball. The
// download is bounded by MaxTarballBytes, the idle timeout and the minimum
// rate.
func (c *Client) DownloadTarball(ctx context.Context, ref Reference, tag string, w io.Writer) (sha256hex string, size int64, err error) {
	h := sha256.New()
	n, err := c.fetch(ctx, ref, c.packURL(ref, tag, TarballName), MaxTarballBytes, io.MultiWriter(w, h))
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// get returns the body of a small JSON document, at most limit bytes.
func (c *Client) get(ctx context.Context, ref Reference, url string, limit int64) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := c.fetch(ctx, ref, url, limit, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// fetch GETs url with ref's registry token and streams the body of a 200
// response into w, refusing one longer than limit. It returns the number of
// bytes written.
func (c *Client) fetch(ctx context.Context, ref Reference, url string, limit int64, w io.Writer) (int64, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	guard := c.newTransferGuard(cancel)
	defer guard.stop()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "mockly")
	if tok := c.Token(ref.Host); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, fmt.Errorf("pack: fetching %s: %w", url, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return 0, fmt.Errorf("pack: %s: %w", url, ErrNotFound)
	case http.StatusUnauthorized, http.StatusForbidden:
		return 0, fmt.Errorf("pack: %s: %s — %s requires authentication; set %s to a registry token",
			url, resp.Status, ref.Host, TokenEnvVar(ref.Host))
	default:
		return 0, fmt.Errorf("pack: %s: unexpected status %s", url, resp.Status)
	}

	n, err := io.Copy(w, io.LimitReader(guard.download(resp.Body), limit+1))
	if err != nil {
		return n, guard.explain(ctx, "reading", url, err)
	}
	if n > limit {
		return n, fmt.Errorf("pack: %s is larger than the %d-byte limit", url, limit)
	}
	return n, nil
}
