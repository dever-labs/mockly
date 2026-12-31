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
- The file is read once, at startup — except the tokens, which are
  [reloaded](index.md#rotating-and-revoking) on `SIGHUP` and when this file or
  the `tokens_file` changes (checked every 30s). Changing any other key takes
  a restart; a reload logs it as such and ignores it.
- Durations are written like `30s`, `1m`, `90s`.
- Sizes in bytes are a plain integer or a number with a unit: `K`, `M`, `G`,
  `T` (or `KB` … `TB`) for powers of 1000, `Ki`, `Mi`, `Gi`, `Ti` (or `KiB` …
  `TiB`) for powers of 1024 — `256Mi`, `10G`.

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

# limits (these are the defaults)
max_connections: 1024
max_concurrent_uploads: 8
max_concurrent_uploads_per_token: 2
max_upload_duration: 10m
min_transfer_rate: 16Ki
min_free_bytes: 256Mi
max_storage_bytes: 0          # 0: no cap
max_namespace_bytes: 0
max_versions_per_pack: 0

tokens:
  - name: ci
    env: MOCKLY_REGISTRY_CI_TOKEN
    publish: ["payments-team", "acme-*"]
  - name: partner
    sha256: "f040e028ad5a7ce1557333c7eb14206b5aa597e0d716151aff1f7a814f035713"
    publish: ["partner-co"]
  - name: developers            # read-only: no publish list
    env: MOCKLY_REGISTRY_READ_TOKEN
  - name: contractor
    sha256: "<hex>"
    read: ["partner-co"]        # on a private registry: only this namespace
    expires: 2027-06-30T00:00:00Z
  - name: operator
    sha256: "<hex>"
    admin: true

# tokens_file: /etc/mockly-registry-tokens/tokens.yaml   # more tokens, reloadable

# tls:                          # serve HTTPS directly (usually a proxy does this)
#   cert_file: /etc/mockly-registry/tls/tls.crt
#   key_file: /etc/mockly-registry/tls/tls.key

# upstream:                     # pull-through mirror, see Mirror mode
#   url: https://mockly-packs.dever.dk
#   namespaces: ["mockly", "vendor-*"]
#   index_ttl: 1m
#   max_lookups_per_second: 20
#   max_concurrent_lookups: 8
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
| `trust_proxy` | bool | `false` | Take the client address in the access log from the last entry of `X-Forwarded-For` (when it is an IP address) instead of from the TCP connection. Enable only when every request arrives through a proxy you control. |
| `shutdown_grace` | duration | `30s` | How long downloads in progress get to finish after `SIGTERM`/`SIGINT` before their connections are closed. Uploads still being received are cut off at once (`503`, retried by the client). The server exits 0 either way. Must not be negative. |
| `metrics_listen` | string | — (not served) | Where `GET /metrics` is served. Omitted: **nowhere**. `main`: on `listen`, next to the API. An address (`":9090"`): on a listener of its own, which also serves `/healthz` and `/readyz` and is not subject to `max_connections` — the port for probes and scrapes. An address must differ from `listen`. |
| `tokens` | list | `[]` | Accepted bearer tokens — see [below](#tokens). With none (and no `tokens_file`), the registry is read-only. |
| `tokens_file` | string | — | A file with more tokens — see [below](#tokens_file). |
| `tls` | object | — | Serve HTTPS directly — see [below](#tls). |
| `upstream` | object | — | Make the registry a pull-through mirror — see [below](#upstream). |
| `max_connections` … `max_versions_per_pack` | | | See [Limits](#limits). |

¹ `storage` has no default in the file format itself; `mockly registry serve`
supplies its `--storage` flag's default, `./mockly-registry`, when neither the
file nor the flag sets it. Set it explicitly in any real deployment.

## Limits

What keeps one client, or a full volume, from taking the registry down. For
the counts, durations and rates, `0` (or omitting the key) means the default
and a negative value means no limit; for the three caps, `0` means no cap and
a negative value is refused. A duration needs its unit, so "no limit" is
written `-1s`: a bare `-1` is refused (`cannot unmarshal !!int` into
`time.Duration`).

| Field | Type | Default | Description |
|---|---|---|---|
| `max_connections` | int | `1024` | Connections open at once on `listen`. Further ones are closed as soon as they are accepted (`mockly_registry_connections_rejected_total`). The `metrics_listen` listener does not count. |
| `max_concurrent_uploads` | int | `8` | Publishes in progress at once, across all tokens. Further ones get `429` with `Retry-After` before any of the upload is read. |
| `max_concurrent_uploads_per_token` | int | `2` | The same, for one token, so one publisher can't take every slot. |
| `max_upload_duration` | duration | `10m` | The longest one upload may take from its first byte to its last (`408` beyond). Independently, an upload or download that moves no byte for 60 seconds is cut off. |
| `min_transfer_rate` | size | `16Ki` | The slowest an upload or a download may run, in bytes per second, averaged over 30 seconds spent waiting for the client. A client that keeps a transfer alive by trickling bytes is cut off (`408` for an upload). |
| `min_free_bytes` | size | `256Mi` | Free space the storage volume must keep. A publish, or a mirror pull, that would leave less (counting the uploads already in flight) is refused with `507` before it is read. Reads keep working; `/readyz` stays `200` with `"status": "degraded"`. |
| `max_storage_bytes` | size | `0` (no cap) | Cap on the total size of the stored `pack.tar.gz` files. A publish over it is refused with `507`. |
| `max_namespace_bytes` | size | `0` (no cap) | The same cap for each namespace alike — what stops a token limited to one namespace from filling the volume. `507` beyond it. |
| `max_versions_per_pack` | int | `0` (no cap) | Versions one pack may have; one more is refused with `400`. Whatever it says, an `index.json` lists at most 10,000 versions (the cap clients enforce), so the 10,001st version of a pack is always a `400`, and a value above 10,000 is never reached. |

## `tokens`

Each entry is one accepted bearer token. See [Tokens](index.md#tokens) for how
to create, scope and rotate them.

| Field | Type | Default | Description |
|---|---|---|---|
| `name` | string | required | Identifies the token in logs and in `mockly auth login` output. Must be unique. |
| `sha256` | string | — | The token's sha256, 64 hex characters (as printed by `mockly registry token`). |
| `env` | string | — | Name of an environment variable that holds the token in plain text. It must be set and non-empty at startup. |
| `publish` | list of strings | `[]` | Namespaces the token may publish to, as glob patterns (`payments-team`, `acme-*`, `*`). Empty or omitted: a read-only token. |
| `read` | list of strings | — (every namespace) | On a `private` registry, the namespaces the token may read and find in search **besides** those `publish` matches, as glob patterns. Omitted: every namespace. `[]`: only the `publish` ones. Other namespaces answer `404`. No effect on a public registry (a warning is logged). See [Read scopes](index.md#read-scopes). |
| `expires` | RFC 3339 time | — (never) | When the token stops being accepted (`401 token expired`), e.g. `2027-06-30T00:00:00Z`. A time in the past is accepted with a warning. See [Expiry](index.md#expiry). |
| `admin` | bool | `false` | Allows the registry's administrative operations, which no `publish` list grants: removing a version for good (`DELETE /v1/packs/{ns}/{name}/{tag}`, `mockly registry remove`). Yanking and deprecating need only `publish` for the namespace. |

Exactly one of `sha256` and `env` must be set. Two entries may not have the
same `name`, nor resolve to the same token — across `tokens` and
`tokens_file` together.

Tokens are reloaded without a restart (see
[Rotating and revoking](index.md#rotating-and-revoking)). An `env` token's
secret is the exception: the process's environment can't change, so rotating
one takes a restart — prefer `sha256` entries for tokens you rotate.

## `tokens_file`

The path of a YAML file holding more tokens, in the same schema:

```yaml
# tokens.yaml
tokens:
  - name: ci
    sha256: "<hex>"
    publish: ["acme-*"]
```

Its tokens are merged with the inline `tokens`. Unknown keys are rejected, as
in the config itself; an empty file means no tokens. The file is watched: a
change to its content is picked up within 30 seconds (and at once on
`SIGHUP`), without a restart — which is what makes it the place for tokens
managed apart from the rest of the configuration, such as a Kubernetes
ConfigMap mounted as a directory (the Helm chart's
[`registry.tokensFile.enabled`](deployment.md#rotating-tokens-without-a-restart)).
A relative path is resolved against the working directory. The path itself is
read at startup: pointing `tokens_file` elsewhere takes a restart. A file that
is missing or invalid at startup is an error; on a reload it keeps the tokens
in force.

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
| `max_lookups_per_second` | number | `20` | How often the upstream may be asked about pack names this mirror knows nothing about (what a client requesting made-up names causes). Requests over it get `429`. Packs already mirrored are not affected. Negative: no limit. |
| `max_concurrent_lookups` | int | `8` | Upstream `index.json` requests in progress at once. Negative: no limit. |
| `honor_removals` | bool | `true` | When the upstream removes a version, delete this mirror's copy and answer `410` for it, as the upstream does. `false` keeps serving a copy pulled before the removal (listed as yanked). See [Yanks and removals upstream](mirror.md#yanks-and-removals-upstream). |
| `token_env` | string | — | Name of an environment variable holding a token for the upstream, if it needs one. Requires an `https` (or loopback) `url`, a non-empty variable, and either `private: true` or `allow_anonymous_proxy: true`. |
| `allow_anonymous_proxy` | bool | `false` | Acknowledges that, with `token_env` set on a registry that is not `private`, anyone who can reach this registry can read everything the upstream token can. Without it that combination is refused at startup. |

## What is checked at startup

The server refuses to start, with a message naming the field, when:

- the file has an unknown key or is not valid YAML;
- `log_format` or `log_level` has an unknown value, `shutdown_grace` or
  `upstream.index_ttl` is negative, or `metrics_listen` is the same address
  as `listen`;
- `max_storage_bytes`, `max_namespace_bytes` or `max_versions_per_pack` is
  negative, or a size is not an integer with an optional unit;
- `tls` lacks one of its files, or the pair cannot be loaded;
- a token has no `name`, a duplicate `name`, neither or both of `sha256` /
  `env`, a malformed hash, an empty environment variable, a bad `publish` or
  `read` pattern, an `expires` that is not an RFC 3339 time, or is the same
  token as another entry;
- `tokens_file` can't be read, is not valid YAML or has an unknown key;
- `upstream.url` is not a bare `http(s)://host[:port]`, or `upstream.token_env`
  is used over plain HTTP, with an empty variable, or on a public registry
  without `allow_anonymous_proxy`;
- the storage directory cannot be created or set up (wrong owner, wrong
  path), or another registry process holds its lock.

A volume that is **full or mounted read-only** is different: the server
starts, logs it at `error` level, serves reads and refuses every publish
(`503`), so a publishing outage never becomes a fetching one.
