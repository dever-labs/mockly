// Package registry is Mockly's self-hostable pack registry server: the
// /v1/packs read path (byte-identical to what a static file host would serve
// from the same storage directory), authenticated immutable publishing,
// search, and an optional pull-through mirror of an upstream registry.
package registry

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config is a registry server's own configuration (registry.yaml). It is
// operational only: nothing here ends up in served content, which is what
// keeps a mirror's bytes identical to its upstream's.
type Config struct {
	// Listen is the address to serve on (default ":5000").
	Listen string `yaml:"listen"`
	// Storage is the directory holding the served v1/ tree. Pointing any static
	// file server at it gives a read-only registry.
	Storage string `yaml:"storage"`
	// Private requires a valid token for every read and search, not just
	// publishing.
	Private bool `yaml:"private"`
	// TLS serves https directly; usually a reverse proxy terminates TLS
	// instead.
	TLS *TLSConfig `yaml:"tls,omitempty"`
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
type UpstreamConfig struct {
	// URL is the upstream's base URL, e.g. https://mockly-packs.dever.dk.
	URL string `yaml:"url"`
	// TokenEnv optionally names an env var holding a token for the upstream.
	TokenEnv string `yaml:"token_env,omitempty"`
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

// DefaultListen is used when Config.Listen is empty.
const DefaultListen = ":5000"

// LoadConfig reads a registry.yaml, rejecting unknown keys.
func LoadConfig(file string) (*Config, error) {
	data, err := os.ReadFile(file)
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
	if c.TLS != nil && (c.TLS.CertFile == "" || c.TLS.KeyFile == "") {
		return nil, errors.New("registry: tls needs both cert_file and key_file")
	}
	if c.Upstream != nil {
		u, err := url.Parse(c.Upstream.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("registry: upstream.url %q must be an http(s) URL", c.Upstream.URL)
		}
		if u.Path != "" && u.Path != "/" {
			return nil, fmt.Errorf("registry: upstream.url %q must not have a path", c.Upstream.URL)
		}
	}

	seen := map[string]bool{}
	var out []token
	for i, tc := range c.Tokens {
		if tc.Name == "" {
			return nil, fmt.Errorf("registry: tokens[%d] has no name", i)
		}
		if seen[tc.Name] {
			return nil, fmt.Errorf("registry: duplicate token name %q", tc.Name)
		}
		seen[tc.Name] = true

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
		for _, p := range tc.Publish {
			if _, err := path.Match(p, ""); err != nil {
				return nil, fmt.Errorf("registry: token %q: bad publish pattern %q: %w", tc.Name, p, err)
			}
		}
		out = append(out, t)
	}
	return out, nil
}

// mayPublish reports whether t may publish into namespace.
func (t *token) mayPublish(namespace string) bool {
	for _, p := range t.publish {
		if ok, _ := path.Match(p, namespace); ok {
			return true
		}
	}
	return false
}
