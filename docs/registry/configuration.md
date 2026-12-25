# Registry configuration

`mockly registry serve --config registry.yaml` reads its configuration from a
YAML file. This page lists every field. A fully commented example for a
Kubernetes deployment is in the repository at
[`configs/registry.example.yaml`](https://github.com/dever-labs/mockly/blob/main/configs/registry.example.yaml).

Rules that apply to the whole file:

- **Unknown keys are rejected** at startup, so a misspelled field cannot be
  silently ignored:

    ```
    Error: registry: parsing b.yaml: yaml: unmarshal errors:
      line 2: field bogus not found in type registry.Config
    ```

- A [flag](index.md#mockly-registry-serve) given on the command line overrides
  the same setting in the file.
- The file is read once, at startup. Changing anything — tokens included —
  takes a restart.
- Durations are written like `30s`, `1m`, `90s`.

## Example

```yaml
# registry.yaml
listen: ":5000"
storage: /var/lib/mockly-registry
private: false

log_format: json
log_level: info
trust_proxy: true
shutdown_grace: 30s
metrics_listen: ":9090"

tokens:
  - name: ci
    env: MOCKLY_REGISTRY_CI_TOKEN
    publish: ["payments-team", "acme-*"]
  - name: partner
    sha256: "b8038c308701fe55d6f5f9705629a913fc5897e2bc88586f5d90212f4a3aa53e"
    publish: ["partner-co"]
  - name: developers            # read-only: no publish list
    env: MOCKLY_REGISTRY_READ_TOKEN

# tls:                          # serve HTTPS directly (usually a proxy does this)
#   cert_file: /etc/mockly-registry/tls/tls.crt
#   key_file: /etc/mockly-registry/tls/tls.key

# upstream:                     # pull-through mirror, see Mirror mode
#   url: https://mockly-packs.dever.dk
#   namespaces: ["mockly", "vendor-*"]
#   index_ttl: 1m
#   token_env: MOCKLY_UPSTREAM_TOKEN
#   allow_anonymous_proxy: false
```

## Top-level fields

| Field | Type | Default | Description |
|---|---|---|---|
| `listen` | string | `":5000"` | Address the registry API is served on (`host:port` or `:port`). |
| `storage` | string | `./mockly-registry` ¹ | Directory holding the served `v1/` tree and everything else the server writes. A relative path is resolved against the **working directory of the process**, not the config file's directory. Created if missing. Exactly one registry process may use it — see [Storage](index.md#storage). |
| `private` | bool | `false` | `false`: anyone can read and search; only publishing needs a token. `true`: every read and search needs a valid token too. `/healthz`, `/readyz` and `/metrics` never need one. |
| `log_format` | string | `text` | `text` or `json`. See [Logging](index.md#logging). |
| `log_level` | string | `info` | `debug`, `info`, `warn` or `error`. Requests are logged at `info`; health, readiness and metrics requests at `debug`. |
| `trust_proxy` | bool | `false` | Take the client address in the access log from the last entry of `X-Forwarded-For` instead of from the TCP connection. Enable only when every request arrives through a proxy you control. |
| `shutdown_grace` | duration | `30s` | How long requests in flight (an upload, say) get to finish after `SIGTERM`/`SIGINT` before the server gives up and exits non-zero. Must not be negative. |
| `metrics_listen` | string | — | Serve `GET /metrics` on this separate address **instead of** on `listen`. Omit it to serve `/metrics` on `listen`. Must differ from `listen`. |
| `tokens` | list | `[]` | Accepted bearer tokens — see [below](#tokens). With none, the registry is read-only. |
| `tls` | object | — | Serve HTTPS directly — see [below](#tls). |
| `upstream` | object | — | Make the registry a pull-through mirror — see [below](#upstream). |

¹ `storage` has no default in the file format itself; `mockly registry serve`
supplies its `--storage` flag's default, `./mockly-registry`, when neither the
file nor the flag sets it. Set it explicitly in any real deployment.

## `tokens`

Each entry is one accepted bearer token. See [Tokens](index.md#tokens) for how
to create, scope and rotate them.

| Field | Type | Default | Description |
|---|---|---|---|
| `name` | string | required | Identifies the token in logs and in `mockly auth login` output. Must be unique. |
| `sha256` | string | — | The token's sha256, 64 hex characters (as printed by `mockly registry token`). |
| `env` | string | — | Name of an environment variable that holds the token in plain text. It must be set and non-empty at startup. |
| `publish` | list of strings | `[]` | Namespaces the token may publish to, as glob patterns (`payments-team`, `acme-*`, `*`). Empty or omitted: a read-only token. |

Exactly one of `sha256` and `env` must be set. Two entries may not have the
same `name`, nor resolve to the same token.

## `tls`

Serves HTTPS on `listen` directly, instead of behind a TLS-terminating proxy.

| Field | Type | Default | Description |
|---|---|---|---|
| `cert_file` | string | required | PEM certificate (chain). |
| `key_file` | string | required | PEM private key. |

Both files are read at startup; renewing a certificate takes a restart.
`metrics_listen`, when set, stays plain HTTP.

## `upstream`

Turns the registry into a [pull-through mirror](mirror.md) of another
registry. Omit the block for a standalone registry.

| Field | Type | Default | Description |
|---|---|---|---|
| `url` | string | required | Base URL of the upstream: `scheme://host[:port]`, `http` or `https`, with no path, query, fragment or credentials. |
| `namespaces` | list of strings | `[]` (every namespace) | The only namespaces ever looked up on the upstream, as glob patterns. Requests for any other namespace are answered from local storage alone, and their names are never sent upstream. |
| `index_ttl` | duration | `1m` | How long an upstream version-list answer (including "no such pack") is reused before the upstream is asked again. Must not be negative. |
| `token_env` | string | — | Name of an environment variable holding a token for the upstream, if it needs one. Requires an `https` (or loopback) `url`, a non-empty variable, and either `private: true` or `allow_anonymous_proxy: true`. |
| `allow_anonymous_proxy` | bool | `false` | Acknowledges that, with `token_env` set on a registry that is not `private`, anyone who can reach this registry can read everything the upstream token can. Without it that combination is refused at startup. |

## What is checked at startup

The server refuses to start, with a message naming the field, when:

- the file has an unknown key or is not valid YAML;
- `log_format` or `log_level` has an unknown value, `shutdown_grace` or
  `upstream.index_ttl` is negative, or `metrics_listen` equals `listen`;
- `tls` lacks one of its files, or the pair cannot be loaded;
- a token has no `name`, a duplicate `name`, neither or both of `sha256` /
  `env`, a malformed hash, an empty environment variable, a bad `publish`
  pattern, or is the same token as another entry;
- `upstream.url` is not a bare `http(s)://host[:port]`, or `upstream.token_env`
  is used over plain HTTP, with an empty variable, or on a public registry
  without `allow_anonymous_proxy`;
- the storage directory cannot be created or written, or another registry
  process holds its lock.
