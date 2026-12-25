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
	"net"
	"net/url"
	"os"
	"path"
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
	// ShutdownGrace is how long in-flight requests (e.g. an upload) get to
	// finish after SIGTERM/SIGINT before the server gives up (default 30s).
	ShutdownGrace time.Duration `yaml:"shutdown_grace,omitempty"`
	// MetricsListen, when set, serves GET /metrics on this separate address
	// instead of on Listen, so metrics needn't be reachable through whatever
	// exposes the registry itself.
	MetricsListen string `yaml:"metrics_listen,omitempty"`
	// Upstream turns the registry into a pull-through mirror of another one.
	Upstream *UpstreamConfig `yaml:"upstream,omitempty"`
	// Tokens are the bearer tokens accepted for publishing (and for reading,
	// when Private is set).
	Tokens []TokenConfig `yaml:"tokens"`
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
}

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
}

// Defaults for the optional Config fields.
const (
	DefaultListen        = ":5000"
	DefaultShutdownGrace = 30 * time.Second
	DefaultIndexTTL      = time.Minute
)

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
	if c.MetricsListen != "" && c.MetricsListen == c.Listen {
		return nil, errors.New("registry: metrics_listen must differ from listen (omit it to serve /metrics on listen)")
	}
	if err := c.Upstream.validate(c.Private); err != nil {
		return nil, err
	}

	names := map[string]bool{}
	digests := map[[sha256.Size]byte]string{}
	var out []token
	for i, tc := range c.Tokens {
		if tc.Name == "" {
			return nil, fmt.Errorf("registry: tokens[%d] has no name", i)
		}
		if names[tc.Name] {
			return nil, fmt.Errorf("registry: duplicate token name %q", tc.Name)
		}
		names[tc.Name] = true

		t := token{name: tc.Name, publish: tc.Publish}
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
		out = append(out, t)
	}
	return out, nil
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
