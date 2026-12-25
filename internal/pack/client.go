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
	"strings"
	"sync"
	"time"
)

// registryTokenEnvPrefix + the host in UPPER_SNAKE form names the env var
// holding a bearer token for that registry, e.g. for
// "mockly-registry.acme.internal:5000":
//
//	MOCKLY_REGISTRY_TOKEN_MOCKLY_REGISTRY_ACME_INTERNAL_5000
//
// It lets ephemeral CI runners authenticate without any stored session.
const registryTokenEnvPrefix = "MOCKLY_REGISTRY_TOKEN_"

// Response size caps for the small JSON documents. The tarball cap is
// MaxTarballBytes. Build and Layout.Publish refuse to produce a manifest.json
// or info.json over its cap, so nothing gets published that can't be read.
const (
	maxIndexBytes    = 4 << 20
	maxManifestBytes = 256 << 10
	maxInfoBytes     = 4 << 20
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

// uploadReader is a request body that keeps timer armed while the transport
// is sending it: the transport only asks for the next chunk once the
// connection has taken the previous one, so a Read re-arms the timer and a
// connection that stops accepting bytes lets it fire (cancelling the
// request). Reaching the end of the body, or closing it, disarms the timer.
type uploadReader struct {
	r     io.ReadCloser
	timer *time.Timer
	d     time.Duration
}

func (u *uploadReader) Read(p []byte) (int, error) {
	n, err := u.r.Read(p)
	if err != nil {
		u.timer.Stop()
	} else {
		u.timer.Reset(u.d)
	}
	return n, err
}

func (u *uploadReader) Close() error {
	u.timer.Stop()
	return u.r.Close()
}

// idleTimeoutReader re-arms timer on every read that delivers bytes; the
// timer firing cancels the request, which unblocks the pending read.
type idleTimeoutReader struct {
	r     io.Reader
	timer *time.Timer
	d     time.Duration
}

func (i *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	if n > 0 {
		i.timer.Reset(i.d)
	}
	return n, err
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

// TokenEnvVar returns the env var name checked for host's bearer token.
// Distinct hosts can share a name (every non-alphanumeric character becomes
// "_"); see TokenEnvConflict.
func TokenEnvVar(host string) string {
	var b strings.Builder
	b.WriteString(registryTokenEnvPrefix)
	for _, r := range strings.ToUpper(NormalizeHost(host)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// TokenFromEnv returns the token in TokenEnvVar(host), or "".
func TokenFromEnv(host string) string {
	return strings.TrimSpace(os.Getenv(TokenEnvVar(host)))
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
	data, err := c.get(ctx, ref, c.packURL(ref, tag, manifestFileName), maxManifestBytes)
	if err != nil {
		return nil, nil, err
	}
	m, err := parseManifest(data)
	if err != nil {
		return nil, nil, err
	}
	if m.Name != ref.Repository() || m.Tag != tag {
		return nil, nil, fmt.Errorf("pack: %s served a manifest for %s:%s when asked for %s:%s",
			ref.Host, m.Name, m.Tag, ref.Repository(), tag)
	}
	if m.Tarball == nil || m.Tarball.SHA256 == "" {
		return nil, nil, fmt.Errorf("pack: manifest for %s:%s has no tarball digest", ref.RepositoryRef(), tag)
	}
	return m, data, nil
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

// FetchTarball downloads pack.tar.gz for an exact tag. The caller must verify
// its digest before trusting it.
func (c *Client) FetchTarball(ctx context.Context, ref Reference, tag string) ([]byte, error) {
	return c.get(ctx, ref, c.packURL(ref, tag, TarballName), MaxTarballBytes)
}

// DownloadTarball streams pack.tar.gz for an exact tag into w instead of
// holding it in memory, and returns its sha256 (hex) and size. The caller
// must compare the digest with the one it expects before trusting what was
// written; on error w may have received a partial tarball.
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
	body, status, err := c.do(ctx, request{
		method: http.MethodPut, url: url, host: ref.Host, limit: maxManifestBytes,
		body: open, size: size, contentType: "application/gzip",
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
		return nil, false, &conflictError{ref: ref, detail: errorDetail(status, body)}
	default:
		return nil, false, statusError(url, ref.Host, status, body)
	}
}

// conflictError is a registry's 409 to a publish, worded by the registry.
type conflictError struct {
	ref    Reference
	detail string
}

func (e *conflictError) Error() string {
	return fmt.Sprintf("pack: %s refused %s: %s", e.ref.Host, e.ref, e.detail)
}

func (e *conflictError) Is(target error) bool { return target == ErrVersionExists }

// Identity is who a registry token belongs to and what it may publish.
type Identity struct {
	Name    string   `json:"name"`
	Publish []string `json:"publish,omitempty"`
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
// timeout, whatever the method: a publish whose upload stops moving and a
// download whose body stops arriving are both cancelled with errStalled.
func (c *Client) send(ctx context.Context, rq request, tok string) ([]byte, int, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	idle := c.IdleTimeout
	if idle <= 0 {
		idle = defaultIdleTimeout
	}
	// Created disarmed: the upload arms it once the transport starts reading
	// the request body, the download once the response headers are in.
	timer := time.AfterFunc(idle, func() { cancel(errStalled) })
	timer.Stop()
	defer timer.Stop()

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
			return &uploadReader{r: rc, timer: timer, d: idle}, nil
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

	stalled := func(doing string, err error) error {
		if errors.Is(context.Cause(ctx), errStalled) {
			return fmt.Errorf("pack: %s %s: %w (no progress for %s)", doing, req.URL, errStalled, idle)
		}
		return fmt.Errorf("pack: %s %s: %w", doing, req.URL, err)
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, 0, stalled(req.Method, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	timer.Reset(idle)
	body := &idleTimeoutReader{r: resp.Body, timer: timer, d: idle}

	if rq.sink != nil && resp.StatusCode == http.StatusOK {
		n, err := io.Copy(rq.sink, io.LimitReader(body, rq.limit+1))
		if err != nil {
			return nil, 0, stalled("reading", err)
		}
		if n > rq.limit {
			return nil, 0, fmt.Errorf("pack: %s is larger than the %d-byte limit", req.URL, rq.limit)
		}
		return nil, resp.StatusCode, nil
	}

	data, err := io.ReadAll(io.LimitReader(body, rq.limit+1))
	if err != nil {
		return nil, 0, stalled("reading", err)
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

// Error is actionable for the common cases: what to run for a 401, and that
// the token (not its absence) is the problem for a 403.
func (e *StatusError) Error() string {
	switch e.Status {
	case http.StatusUnauthorized:
		return fmt.Sprintf("pack: %s: %d %s — %s requires authentication; run `mockly auth login %s` or set %s",
			e.URL, e.Status, e.Detail, e.Host, e.Host, TokenEnvVar(e.Host))
	case http.StatusForbidden:
		return fmt.Sprintf("pack: %s: %d %s — your %s token isn't allowed to do this", e.URL, e.Status, e.Detail, e.Host)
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

func statusError(url, host string, status int, body []byte) error {
	return &StatusError{URL: url, Host: host, Status: status, Detail: errorDetail(status, body)}
}
