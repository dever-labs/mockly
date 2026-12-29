package registry_test

import (
	"strings"
	"testing"

	"github.com/dever-labs/mockly/internal/registry"
)

// TestConfigValidationMessages pins down why each invalid config is
// refused — TestConfigValidation only checks that it is — and that the
// configs next to each refusal are accepted.
func TestConfigValidationMessages(t *testing.T) {
	t.Setenv("EMPTY_TOKEN", "")
	t.Setenv("SAME_TOKEN", "same-secret")
	t.Setenv("UP_TOKEN", "upstream-secret")
	sha := func(c byte) string { return strings.Repeat(string(c), 64) }
	up := func(u registry.UpstreamConfig) *registry.UpstreamConfig { return &u }

	for _, tc := range []struct {
		name string
		cfg  registry.Config
		want string // "" = accepted
	}{
		// Caps: 0 is "no cap", negative is a mistake.
		{"zero caps", registry.Config{}, ""},
		{"negative max_storage_bytes", registry.Config{MaxStorageBytes: -1}, "must not be negative"},
		{"negative max_namespace_bytes", registry.Config{MaxNamespaceBytes: -1}, "must not be negative"},
		{"negative max_versions_per_pack", registry.Config{MaxVersionsPerPack: -1}, "must not be negative"},
		{"positive caps", registry.Config{MaxStorageBytes: 1 << 30, MaxNamespaceBytes: 1 << 20, MaxVersionsPerPack: 5}, ""},

		// Tokens.
		{"token without a name", registry.Config{Tokens: []registry.TokenConfig{{SHA256: sha('a')}}}, "tokens[0] has no name"},
		{"second token without a name", registry.Config{Tokens: []registry.TokenConfig{{Name: "a", SHA256: sha('a')}, {Env: "SAME_TOKEN"}}}, "tokens[1] has no name"},
		{"token with neither value", registry.Config{Tokens: []registry.TokenConfig{{Name: "a"}}}, `token "a" needs sha256 or env`},
		{"token with both values", registry.Config{Tokens: []registry.TokenConfig{{Name: "a", Env: "SAME_TOKEN", SHA256: sha('a')}}}, "sets both sha256 and env"},
		{"short sha256", registry.Config{Tokens: []registry.TokenConfig{{Name: "a", SHA256: "abc"}}}, "must be 64 hex characters"},
		{"non-hex sha256", registry.Config{Tokens: []registry.TokenConfig{{Name: "a", SHA256: sha('z')}}}, "must be 64 hex characters"},
		{"upper-case sha256", registry.Config{Tokens: []registry.TokenConfig{{Name: "a", SHA256: sha('A')}}}, ""},
		{"empty env", registry.Config{Tokens: []registry.TokenConfig{{Name: "a", Env: "EMPTY_TOKEN"}}}, "env var EMPTY_TOKEN is empty"},
		{"duplicate name", registry.Config{Tokens: []registry.TokenConfig{{Name: "a", SHA256: sha('a')}, {Name: "a", SHA256: sha('b')}}}, `duplicate token name "a"`},
		{"duplicate secret", registry.Config{Tokens: []registry.TokenConfig{{Name: "a", Env: "SAME_TOKEN"}, {Name: "b", SHA256: hexSHA256("same-secret")}}}, "are the same token"},
		{"bad publish pattern", registry.Config{Tokens: []registry.TokenConfig{{Name: "a", SHA256: sha('a'), Publish: []string{"["}}}}, "bad publish pattern"},

		// Upstream URL.
		{"upstream not a URL", registry.Config{Upstream: up(registry.UpstreamConfig{URL: "://"})}, "must be an http(s) URL"},
		{"upstream without a host", registry.Config{Upstream: up(registry.UpstreamConfig{URL: "https://"})}, "must be an http(s) URL"},
		{"upstream with a query", registry.Config{Upstream: up(registry.UpstreamConfig{URL: "https://r.example?x=1"})}, "must be just scheme://host[:port]"},
		{"upstream with a trailing slash", registry.Config{Upstream: up(registry.UpstreamConfig{URL: "https://r.example/"})}, ""},

		// upstream.token_env.
		{"token_env not a variable name", registry.Config{Private: true, Upstream: up(registry.UpstreamConfig{URL: "https://r.example", TokenEnv: "1BAD"})}, `upstream.token_env "1BAD" is not an environment variable name`},
		{"token_env with a dash", registry.Config{Private: true, Upstream: up(registry.UpstreamConfig{URL: "https://r.example", TokenEnv: "UP-TOKEN"})}, "is not an environment variable name"},
		{"token_env over plain http", registry.Config{Private: true, Upstream: up(registry.UpstreamConfig{URL: "http://r.example", TokenEnv: "UP_TOKEN"})}, "plain http"},
		{"token_env over loopback http", registry.Config{Private: true, Upstream: up(registry.UpstreamConfig{URL: "http://127.0.0.1:1", TokenEnv: "UP_TOKEN"})}, ""},
		{"token_env over localhost http", registry.Config{Private: true, Upstream: up(registry.UpstreamConfig{URL: "http://localhost:1", TokenEnv: "UP_TOKEN"})}, ""},
		{"token_env empty", registry.Config{Private: true, Upstream: up(registry.UpstreamConfig{URL: "https://r.example", TokenEnv: "EMPTY_TOKEN"})}, "env var EMPTY_TOKEN is empty"},
		{"token_env on a public registry", registry.Config{Upstream: up(registry.UpstreamConfig{URL: "https://r.example", TokenEnv: "UP_TOKEN"})}, "isn't private"},
		{"token_env on a public registry, proxy allowed", registry.Config{Upstream: up(registry.UpstreamConfig{URL: "https://r.example", TokenEnv: "UP_TOKEN", AllowAnonymousProxy: true})}, ""},

		// Listeners.
		{"metrics_listen unresolvable", registry.Config{MetricsListen: "localhost:notaport"}, "metrics_listen"},
		{"metrics_listen on another port", registry.Config{Listen: "127.0.0.1:5000", MetricsListen: "127.0.0.1:5001"}, ""},
		{"metrics_listen wildcard over listen", registry.Config{Listen: "127.0.0.1:5000", MetricsListen: ":5000"}, "is the same address as listen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.Storage = t.TempDir()
			srv, err := registry.New(cfg, nil)
			if err == nil {
				srv.Close()
			}
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("config refused: %v", err)
			case tc.want != "" && err == nil:
				t.Fatalf("config accepted, want an error containing %q", tc.want)
			case tc.want != "" && !strings.Contains(err.Error(), tc.want):
				t.Fatalf("error %q, want it to contain %q", err, tc.want)
			}
		})
	}
}
