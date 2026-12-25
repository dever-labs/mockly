package pack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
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
	// Defaults to TokenFromEnv.
	Token func(host string) string
	// IdleTimeout aborts a download when no response body bytes arrive for
	// this long. Zero means the default (60s).
	IdleTimeout time.Duration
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

// errStalled is the cancellation cause set when a download makes no progress
// for the client's idle timeout.
var errStalled = errors.New("transfer stalled")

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
func TokenEnvVar(host string) string {
	var b strings.Builder
	b.WriteString(registryTokenEnvPrefix)
	for _, r := range strings.ToUpper(host) {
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

// FetchTarball downloads pack.tar.gz for an exact tag. The caller must verify
// its digest before trusting it.
func (c *Client) FetchTarball(ctx context.Context, ref Reference, tag string) ([]byte, error) {
	return c.get(ctx, ref, c.packURL(ref, tag, TarballName), MaxTarballBytes)
}

func (c *Client) get(ctx context.Context, ref Reference, url string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "mockly")
	if tok := c.Token(ref.Host); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("pack: fetching %s: %w", url, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, fmt.Errorf("pack: %s: %w", url, ErrNotFound)
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("pack: %s: %s — %s requires authentication; set %s to a registry token",
			url, resp.Status, ref.Host, TokenEnvVar(ref.Host))
	default:
		return nil, fmt.Errorf("pack: %s: unexpected status %s", url, resp.Status)
	}

	idle := c.IdleTimeout
	if idle <= 0 {
		idle = defaultIdleTimeout
	}
	timer := time.AfterFunc(idle, func() { cancel(errStalled) })
	defer timer.Stop()
	body := &idleTimeoutReader{r: resp.Body, timer: timer, d: idle}

	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		if errors.Is(context.Cause(ctx), errStalled) {
			return nil, fmt.Errorf("pack: reading %s: %w (no data for %s)", url, errStalled, idle)
		}
		return nil, fmt.Errorf("pack: reading %s: %w", url, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("pack: %s is larger than the %d-byte limit", url, limit)
	}
	return data, nil
}
