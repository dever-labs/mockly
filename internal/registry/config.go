// Package registry is Mockly's self-hostable pack registry server: the
// /v1/packs read path (byte-identical to what a static file host would serve
// from the same storage directory), authenticated immutable publishing,
// search, and an optional pull-through mirror of an upstream registry.
package registry

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is a registry server's own configuration (registry.yaml). It is
// operational only: nothing here ends up in served content, which is what
// keeps a mirror's bytes identical to its upstream's.
type Config struct {
	// Listen is the address to serve on (default ":5000").
	Listen string `yaml:"listen"`
	// Storage is the directory holding the served v1/ tree. Pointing any static
	// file server at it gives a read-only registry. A relative path is
	// resolved against the process's working directory (not the config
	// file's directory). Everything the server writes — packs, uploads in
	// progress, its lock file — goes under this directory and nowhere else,
	// and exactly one registry process may use it at a time.
	Storage string `yaml:"storage"`
	// Private requires a valid token for every read and search, not just
	// publishing.
	Private bool `yaml:"private"`
	// TLS serves https directly; usually a reverse proxy terminates TLS
	// instead.
	TLS *TLSConfig `yaml:"tls,omitempty"`
	// LogFormat is "text" (default) or "json".
	LogFormat string `yaml:"log_format,omitempty"`
	// LogLevel is "debug", "info" (default), "warn" or "error". Requests are
	// logged at info; health, readiness and metrics probes at debug.
	LogLevel string `yaml:"log_level,omitempty"`
	// TrustProxy makes the access log take the client address from the last
	// entry of X-Forwarded-For (the one appended by the proxy directly in
	// front of the registry) instead of the connection's peer address. Set it
	// only when every request arrives through such a proxy.
	TrustProxy bool `yaml:"trust_proxy,omitempty"`
	// ShutdownGrace is how long in-flight downloads get to finish after
	// SIGTERM/SIGINT before their connections are closed (default 30s).
	// Uploads in progress are cancelled at once (publishing is idempotent
	// and the client retries). The server exits 0 either way.
	ShutdownGrace time.Duration `yaml:"shutdown_grace,omitempty"`
	// MetricsListen says where GET /metrics (Prometheus, unauthenticated) is
	// served:
	//
	//	""        nowhere (the default): metrics are not exposed
	//	"main"    on Listen, next to the registry API
	//	address   on a listener of its own (":9090"), which also serves
	//	          /healthz and /readyz, so probes and scrapes needn't go
	//	          through whatever exposes the registry itself and aren't
	//	          subject to max_connections
	MetricsListen string `yaml:"metrics_listen,omitempty"`
	// MaxConnections caps the connections open on Listen at once; further
	// ones are closed as soon as they are accepted. 0 means the default
	// (1024), negative means no limit.
	MaxConnections int `yaml:"max_connections,omitempty"`
	// MaxConcurrentUploads caps the publishes in progress at once, across
	// all tokens; further ones get 429 with Retry-After before any of the
	// upload is read. 0 means the default (8), negative means no limit.
	MaxConcurrentUploads int `yaml:"max_concurrent_uploads,omitempty"`
	// MaxConcurrentUploadsPerToken is the same cap for one token, so one
	// publisher can't use every slot. 0 means the default (2), negative
	// means no limit.
	MaxConcurrentUploadsPerToken int `yaml:"max_concurrent_uploads_per_token,omitempty"`
	// MaxUploadDuration is the longest one upload may take from its first
	// byte to its last, however steadily it moves (default 10m; negative
	// means no limit). Uploads are also cut off after 60s without a byte
	// and when slower than MinTransferRate.
	MaxUploadDuration time.Duration `yaml:"max_upload_duration,omitempty"`
	// MinTransferRate is the slowest an upload or a download may run, in
	// bytes per second, averaged over 30s spent waiting for the peer: a
	// client that keeps a transfer alive by trickling bytes is cut off.
	// 0 means the default (16KiB/s), negative disables the rule.
	MinTransferRate ByteSize `yaml:"min_transfer_rate,omitempty"`
	// MinFreeBytes is the free space the storage volume must keep: a publish
	// (or a mirror pull) that finds less is refused with 507, so the volume
	// never fills up completely. 0 means the default (256MiB), negative
	// disables the check.
	MinFreeBytes ByteSize `yaml:"min_free_bytes,omitempty"`
	// MaxStorageBytes caps the total size of the stored pack tarballs; a
	// publish that would exceed it is refused with 507. 0 means no cap.
	MaxStorageBytes ByteSize `yaml:"max_storage_bytes,omitempty"`
	// MaxNamespaceBytes caps the total size of the tarballs stored under any
	// one namespace, so a token limited to a namespace can only fill that
	// much; a publish that would exceed it is refused with 507. 0 means no
	// cap.
	MaxNamespaceBytes ByteSize `yaml:"max_namespace_bytes,omitempty"`
	// MaxVersionsPerPack caps the versions one pack may have; publishing
	// another is refused with 400. 0 means no cap other than the 10,000
	// versions (and 4 MiB) an index.json may hold, which clients enforce;
	// a value above 10,000 is never reached.
	MaxVersionsPerPack int `yaml:"max_versions_per_pack,omitempty"`
	// Upstream turns the registry into a pull-through mirror of another one.
	Upstream *UpstreamConfig `yaml:"upstream,omitempty"`
	// Tokens are the bearer tokens accepted for publishing (and for reading,
	// when Private is set).
	Tokens []TokenConfig `yaml:"tokens"`
	// TokensFile optionally names a YAML file holding more tokens, as
	// "tokens: [...]" in the same schema as Tokens. Its tokens are merged with
	// the inline ones (a name or a token may appear only once across both).
	// Unlike the rest of the configuration it is watched: tokens — inline or
	// in this file — are reloaded on SIGHUP and when either file's content
	// changes. A relative path is resolved against the working directory.
	TokensFile string `yaml:"tokens_file,omitempty"`
}

// TLSConfig points at a PEM certificate and key.
type TLSConfig struct {
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
}

// UpstreamConfig is the registry a mirror pulls from on a cache miss.
//
// A pack belongs either to this registry or to the upstream, never both: a
// pack with any locally published version is never looked up on, merged with
// or pulled from the upstream, and a name the upstream has can't be
// published to locally.
type UpstreamConfig struct {
	// URL is the upstream's base URL, e.g. https://mockly-packs.dever.dk.
	URL string `yaml:"url"`
	// TokenEnv optionally names an env var holding a token for the upstream.
	// It needs an https (or loopback) URL, and either Private or
	// AllowAnonymousProxy.
	TokenEnv string `yaml:"token_env,omitempty"`
	// Namespaces, when set, lists the only namespaces ever looked up on the
	// upstream, as path.Match patterns (the same matching as a token's
	// publish list). Requests for any other namespace are answered from
	// local storage alone and their names never leave this registry. Empty
	// means every namespace may be looked up (still never a pack that has
	// locally published versions).
	Namespaces []string `yaml:"namespaces,omitempty"`
	// AllowAnonymousProxy acknowledges that, with TokenEnv set on a registry
	// that isn't Private, anyone who can reach this registry can read
	// everything the upstream token can. Without it that combination is
	// refused at startup.
	AllowAnonymousProxy bool `yaml:"allow_anonymous_proxy,omitempty"`
	// IndexTTL is how long an upstream index.json lookup (including "no such
	// pack") is reused before the upstream is asked again (default 1m).
	IndexTTL time.Duration `yaml:"index_ttl,omitempty"`
	// MaxLookupsPerSecond limits how often the upstream is asked about pack
	// names this mirror knows nothing about — which is what an anonymous
	// client asking for made-up names causes. Requests over the limit get
	// 429. Packs already mirrored are not subject to it. 0 means the default
	// (20), negative means no limit.
	MaxLookupsPerSecond float64 `yaml:"max_lookups_per_second,omitempty"`
	// MaxConcurrentLookups caps the upstream index requests in progress at
	// once. 0 means the default (8), negative means no limit.
	MaxConcurrentLookups int `yaml:"max_concurrent_lookups,omitempty"`
	// HonorRemovals (default true) makes the mirror delete its copy of a
	// version the upstream removed, once it sees the removal (within
	// index_ttl), and answer 410 for it as the upstream does. false keeps
	// serving a copy pulled before the removal (still listed as yanked).
	HonorRemovals *bool `yaml:"honor_removals,omitempty"`
}

// honorRemovals is HonorRemovals with its default.
func (u *UpstreamConfig) honorRemovals() bool { return u.HonorRemovals == nil || *u.HonorRemovals }

// TokenConfig is one accepted bearer token. The token itself is never
// written in the config: give either its sha256 (hex) or the name of an env
// var that holds it.
type TokenConfig struct {
	// Name identifies the token in logs and `mockly auth login` output.
	Name string `yaml:"name"`
	// SHA256 is the hex sha256 of the token (`mockly registry token` prints
	// one alongside a fresh token).
	SHA256 string `yaml:"sha256,omitempty"`
	// Env names an env var holding the token in plain text.
	Env string `yaml:"env,omitempty"`
	// Publish lists the namespaces this token may publish to, as path.Match
	// patterns ("payments-team", "acme-*", "*"). Empty means read-only.
	Publish []string `yaml:"publish,omitempty"`
	// Read, on a private registry, limits the namespaces this token may read
	// (and find in search) to these patterns plus the ones it may publish to.
	// Omitted means every namespace; an empty list means only the publish
	// namespaces. On a public registry anyone reads everything, so it has no
	// effect there.
	Read []string `yaml:"read,omitempty"`
	// Expires, an RFC 3339 time, is when the token stops being accepted
	// (401 "token expired"). Omitted means never.
	Expires string `yaml:"expires,omitempty"`
	// Admin allows the registry's administrative operations, which no
	// publish scope grants.
	Admin bool `yaml:"admin,omitempty"`
}

// tokensFile is the shape of Config.TokensFile.
type tokensFile struct {
	Tokens []TokenConfig `yaml:"tokens"`
}

// Defaults for the optional Config fields.
const (
	DefaultListen                       = ":5000"
	DefaultShutdownGrace                = 30 * time.Second
	DefaultIndexTTL                     = time.Minute
	DefaultMaxConnections               = 1024
	DefaultMaxConcurrentUploads         = 8
	DefaultMaxConcurrentUploadsPerToken = 2
	DefaultMaxUploadDuration            = 10 * time.Minute
	DefaultMinTransferRate              = 16 << 10
	DefaultMinFreeBytes                 = 256 << 20
	DefaultMaxLookupsPerSecond          = 20
	DefaultMaxConcurrentLookups         = 8

	// MetricsOnMain is the metrics_listen value that serves /metrics on the
	// main listener.
	MetricsOnMain = "main"
)

// ByteSize is a number of bytes in registry.yaml: a plain integer, or a
// number with a unit — K, M, G (or KB, MB, GB) for powers of 1000 and Ki, Mi,
// Gi (or KiB, MiB, GiB) for powers of 1024, e.g. "256Mi".
type ByteSize int64

// UnmarshalYAML implements yaml.Unmarshaler.
func (b *ByteSize) UnmarshalYAML(node *yaml.Node) error {
	n, err := ParseByteSize(node.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", node.Line, err)
	}
	*b = n
	return nil
}

// ParseByteSize parses a ByteSize as it is written in registry.yaml.
func ParseByteSize(s string) (ByteSize, error) {
	s = strings.TrimSpace(s)
	units := []struct {
		suffix string
		factor int64
	}{
		{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40},
		{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40},
		{"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"TB", 1e12},
		{"K", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12},
		{"B", 1},
	}
	num, factor := s, int64(1)
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			num, factor = strings.TrimSpace(strings.TrimSuffix(s, u.suffix)), u.factor
			break
		}
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || (n > 0 && n > (1<<62)/factor) || (n < 0 && factor != 1) {
		return 0, fmt.Errorf("%q is not a size in bytes (use an integer, optionally with a unit such as 256Mi or 10G)", s)
	}
	return ByteSize(n * factor), nil
}

// orDefault resolves the "0 means the default, negative means off"
// convention of the limit settings: it returns the effective limit, where 0
// now means there is none.
func orDefault[T int | int64 | float64 | ByteSize | time.Duration](v, def T) T {
	switch {
	case v == 0:
		return def
	case v < 0:
		return 0
	}
	return v
}

func (c *Config) maxConnections() int { return orDefault(c.MaxConnections, DefaultMaxConnections) }
func (c *Config) maxUploads() int {
	return orDefault(c.MaxConcurrentUploads, DefaultMaxConcurrentUploads)
}
func (c *Config) maxUploadsPerToken() int {
	return orDefault(c.MaxConcurrentUploadsPerToken, DefaultMaxConcurrentUploadsPerToken)
}
func (c *Config) maxUploadDuration() time.Duration {
	return orDefault(c.MaxUploadDuration, DefaultMaxUploadDuration)
}
func (c *Config) minTransferRate() int64 {
	return int64(orDefault(c.MinTransferRate, DefaultMinTransferRate))
}
func (c *Config) minFreeBytes() uint64 {
	return uint64(orDefault(c.MinFreeBytes, DefaultMinFreeBytes)) //nolint:gosec // never negative
}
func (c *Config) shutdownGrace() time.Duration {
	if c.ShutdownGrace == 0 {
		return DefaultShutdownGrace
	}
	return c.ShutdownGrace
}
func (c *Config) listenAddr() string {
	if c.Listen == "" {
		return DefaultListen
	}
	return c.Listen
}

// metricsOnMain and metricsAddr say where /metrics is served: on the main
// listener, on an address of its own, or (neither) nowhere.
func (c *Config) metricsOnMain() bool { return c.MetricsListen == MetricsOnMain }
func (c *Config) metricsAddr() string {
	if c.MetricsListen == MetricsOnMain {
		return ""
	}
	return c.MetricsListen
}

// Validate reports whether the configuration is usable, without starting
// anything.
func (c *Config) Validate() error {
	_, err := c.validate()
	return err
}

// LoadConfig reads a registry.yaml, rejecting unknown keys.
func LoadConfig(file string) (*Config, error) {
	data, err := os.ReadFile(file) //nolint:gosec // the operator's config file
	if err != nil {
		return nil, err
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("registry: parsing %s: %w", file, err)
	}
	return &cfg, nil
}

// token is a validated TokenConfig with its digest resolved.
type token struct {
	name    string
	digest  [sha256.Size]byte
	publish []string
	// read is nil when the token may read every namespace.
	read    []string
	expires time.Time // zero: never
	admin   bool
}

// validate checks the config and resolves token digests.
func (c *Config) validate() ([]token, error) {
	if c.Storage == "" {
		return nil, errors.New("registry: storage is required")
	}
	if c.TLS != nil {
		if c.TLS.CertFile == "" || c.TLS.KeyFile == "" {
			return nil, errors.New("registry: tls needs both cert_file and key_file")
		}
		if _, err := tls.LoadX509KeyPair(c.TLS.CertFile, c.TLS.KeyFile); err != nil {
			return nil, fmt.Errorf("registry: tls: %w", err)
		}
	}
	if _, err := parseLogFormat(c.LogFormat); err != nil {
		return nil, err
	}
	if _, err := parseLogLevel(c.LogLevel); err != nil {
		return nil, err
	}
	if c.ShutdownGrace < 0 {
		return nil, fmt.Errorf("registry: shutdown_grace %s must not be negative", c.ShutdownGrace)
	}
	if addr := c.metricsAddr(); addr != "" {
		same, err := sameListenAddr(addr, c.listenAddr())
		if err != nil {
			return nil, fmt.Errorf("registry: metrics_listen: %w", err)
		}
		if same {
			return nil, fmt.Errorf("registry: metrics_listen %q is the same address as listen %q (set metrics_listen: %s to serve /metrics on listen)", addr, c.listenAddr(), MetricsOnMain)
		}
	}
	if c.MaxStorageBytes < 0 || c.MaxNamespaceBytes < 0 || c.MaxVersionsPerPack < 0 {
		return nil, errors.New("registry: max_storage_bytes, max_namespace_bytes and max_versions_per_pack must not be negative (0 means no cap)")
	}
	if err := c.Upstream.validate(c.Private); err != nil {
		return nil, err
	}

	return c.resolveTokens()
}

// resolveTokens validates the inline tokens and those of TokensFile, and
// resolves their digests. It is all a reload re-runs.
func (c *Config) resolveTokens() ([]token, error) {
	all := c.Tokens
	if c.TokensFile != "" {
		more, err := loadTokensFile(c.TokensFile)
		if err != nil {
			return nil, err
		}
		all = append(slices.Clip(all), more...)
	}
	names := map[string]bool{}
	digests := map[[sha256.Size]byte]string{}
	out := make([]token, 0, len(all))
	for i, tc := range all {
		if tc.Name == "" {
			return nil, fmt.Errorf("registry: tokens[%d] has no name", i)
		}
		if names[tc.Name] {
			return nil, fmt.Errorf("registry: duplicate token name %q", tc.Name)
		}
		names[tc.Name] = true

		t := token{name: tc.Name, publish: tc.Publish, read: tc.Read, admin: tc.Admin}
		switch {
		case tc.SHA256 != "" && tc.Env != "":
			return nil, fmt.Errorf("registry: token %q sets both sha256 and env; use one", tc.Name)
		case tc.SHA256 != "":
			raw, err := hex.DecodeString(strings.ToLower(tc.SHA256))
			if err != nil || len(raw) != sha256.Size {
				return nil, fmt.Errorf("registry: token %q: sha256 must be 64 hex characters", tc.Name)
			}
			copy(t.digest[:], raw)
		case tc.Env != "":
			v := strings.TrimSpace(os.Getenv(tc.Env))
			if v == "" {
				return nil, fmt.Errorf("registry: token %q: env var %s is empty", tc.Name, tc.Env)
			}
			t.digest = sha256.Sum256([]byte(v))
		default:
			return nil, fmt.Errorf("registry: token %q needs sha256 or env", tc.Name)
		}
		// One secret under two names would authenticate as whichever entry
		// came last, with that entry's publish rights — refuse the ambiguity.
		if other, dup := digests[t.digest]; dup {
			return nil, fmt.Errorf("registry: tokens %q and %q are the same token; give each name its own", other, tc.Name)
		}
		digests[t.digest] = tc.Name
		if err := validPatterns(tc.Publish); err != nil {
			return nil, fmt.Errorf("registry: token %q: bad publish pattern %w", tc.Name, err)
		}
		if err := validPatterns(tc.Read); err != nil {
			return nil, fmt.Errorf("registry: token %q: bad read pattern %w", tc.Name, err)
		}
		if tc.Expires != "" {
			at, err := time.Parse(time.RFC3339, tc.Expires)
			if err != nil {
				return nil, fmt.Errorf("registry: token %q: expires %q is not an RFC 3339 time (e.g. 2027-01-31T00:00:00Z)", tc.Name, tc.Expires)
			}
			t.expires = at
		}
		out = append(out, t)
	}
	return out, nil
}

// loadTokensFile reads a tokens_file, rejecting unknown keys.
func loadTokensFile(file string) ([]TokenConfig, error) {
	data, err := os.ReadFile(file) //nolint:gosec // the operator's tokens file
	if err != nil {
		return nil, fmt.Errorf("registry: tokens_file: %w", err)
	}
	var tf tokensFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&tf); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("registry: parsing tokens_file %s: %w", file, err)
	}
	return tf.Tokens, nil
}

// validate checks the upstream block; private is Config.Private.
func (u *UpstreamConfig) validate(private bool) error {
	if u == nil {
		return nil
	}
	parsed, err := url.Parse(u.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("registry: upstream.url %q must be an http(s) URL", u.URL)
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return fmt.Errorf("registry: upstream.url %q must not have a path", u.URL)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("registry: upstream.url %q must be just scheme://host[:port]", u.URL)
	}
	if err := validPatterns(u.Namespaces); err != nil {
		return fmt.Errorf("registry: upstream.namespaces: bad pattern %w", err)
	}
	if u.IndexTTL < 0 {
		return fmt.Errorf("registry: upstream.index_ttl %s must not be negative", u.IndexTTL)
	}
	if u.TokenEnv == "" {
		return nil
	}
	if !envNameRe.MatchString(u.TokenEnv) {
		return fmt.Errorf("registry: upstream.token_env %q is not an environment variable name", u.TokenEnv)
	}
	if parsed.Scheme != "https" && !isLoopback(parsed.Hostname()) {
		return fmt.Errorf("registry: upstream.token_env is set but upstream.url %q is plain http, which would send the token unencrypted; use https", u.URL)
	}
	if strings.TrimSpace(os.Getenv(u.TokenEnv)) == "" {
		return fmt.Errorf("registry: upstream.token_env: env var %s is empty", u.TokenEnv)
	}
	if !private && !u.AllowAnonymousProxy {
		return errors.New("registry: upstream.token_env is set on a registry that isn't private, so anyone who can reach it could read everything the upstream token can; " +
			"set private: true, or upstream.allow_anonymous_proxy: true if that is intended")
	}
	return nil
}

var envNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// sameListenAddr reports whether two listen addresses would bind the same
// socket: the same port on the same address, where an address that is
// missing or unspecified (":5000", "0.0.0.0:5000", "[::]:5000") is every
// address. Port 0 (pick one) never collides.
func sameListenAddr(a, b string) (bool, error) {
	ta, err := net.ResolveTCPAddr("tcp", a)
	if err != nil {
		return false, err
	}
	tb, err := net.ResolveTCPAddr("tcp", b)
	if err != nil {
		return false, nil //nolint:nilerr // listen's own problem; binding reports it
	}
	if ta.Port != tb.Port || ta.Port == 0 {
		return false, nil
	}
	wild := func(ip net.IP) bool { return len(ip) == 0 || ip.IsUnspecified() }
	return wild(ta.IP) || wild(tb.IP) || ta.IP.Equal(tb.IP), nil
}

// validPatterns checks every pattern is a well-formed path.Match pattern.
func validPatterns(patterns []string) error {
	for _, p := range patterns {
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("%q: %w", p, err)
		}
	}
	return nil
}

// matchAny reports whether s matches any of the path.Match patterns.
func matchAny(patterns []string, s string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, s); ok {
			return true
		}
	}
	return false
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// mayPublish reports whether t may publish into namespace.
func (t *token) mayPublish(namespace string) bool {
	return matchAny(t.publish, namespace)
}

// mayRead reports whether t may read namespace on a private registry: every
// namespace when it has no read list, otherwise those it may publish to and
// those its read list names.
func (t *token) mayRead(namespace string) bool {
	return t.read == nil || matchAny(t.publish, namespace) || matchAny(t.read, namespace)
}

// expired reports whether t is no longer accepted at now.
func (t *token) expired(now time.Time) bool {
	return !t.expires.IsZero() && !now.Before(t.expires)
}
