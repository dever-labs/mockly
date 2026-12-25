# Pack Registry

A pack registry is where [mock packs](../packs/index.md) are published to and
fetched from. Mockly's own is part of the `mockly` binary:

```sh
mockly registry serve --storage ./registry --token-env REGISTRY_TOKEN
```

It is a small HTTP server over a directory of files. It serves packs,
accepts authenticated publishes of immutable versions, answers searches, and
can optionally [mirror another registry](mirror.md). It has no database and no
web UI.

- **This page** — run one, issue tokens, where the data lives, the HTTP
  endpoints, logs, metrics and security notes.
- [Configuration](configuration.md) — every `registry.yaml` field.
- [Deployment](deployment.md) — reverse proxies, the container image,
  Kubernetes and the Helm chart, backups.
- [Mirror mode](mirror.md) — pull-through mirroring of an upstream registry.
- [Releasing mockly-packs.dever.dk](release-and-rollback.md) — how the public
  registry run by dever-labs is released, verified and rolled back.

## Quick start

```sh
# 1. Make a token. Keep `token` secret; `sha256` goes in the config.
mockly registry token
```

```
token:  mkr_68b4e4a147bcbf0b848053c20b886cb7fc438fd6dfdaf88feba6c98a33f18d66
sha256: b8038c308701fe55d6f5f9705629a913fc5897e2bc88586f5d90212f4a3aa53e
```

```yaml
# registry.yaml
listen: "127.0.0.1:5000"
storage: ./registry-data
tokens:
  - name: ci
    sha256: b8038c308701fe55d6f5f9705629a913fc5897e2bc88586f5d90212f4a3aa53e
    publish: ["payments-team"]
```

```sh
# 2. Serve
mockly registry serve --config registry.yaml
```

```
time=2026-12-25T01:39:01.502Z level=INFO msg="registry listening" addr=127.0.0.1:5000 metrics_addr="" storage=/srv/registry-data mirror_of="" private=false tls=false tokens=1
```

```sh
# 3. Publish to it and read from it
echo "$TOKEN" | mockly auth login localhost:5000 --token-stdin
mockly publish ./payments-api -t localhost:5000/payments-team/payments-api:1.0.0
curl http://localhost:5000/v1/packs/payments-team/payments-api/index.json
```

Clients use plain HTTP only for loopback hosts. A registry that other
machines use must be reachable over **HTTPS** — see
[Deployment](deployment.md#behind-a-tls-terminating-proxy-or-gateway).

## `mockly registry serve`

```
mockly registry serve [flags]
```

| Flag | Default | Description |
|---|---|---|
| `--config <file>` | — | Path to a [`registry.yaml`](configuration.md). |
| `--listen <addr>` | `:5000` | Address to listen on. |
| `--storage <dir>` | `./mockly-registry` | Directory to store packs in, relative to the working directory. |
| `--private` | `false` | Require a token for reads and search too. |
| `--token-env <VAR>` | — | Also accept the token held in this environment variable, for publishing to **every** namespace. The token is named after the variable in logs. |
| `--upstream <url>` | — | [Mirror](mirror.md) this upstream registry. Overrides `upstream.url` only. |
| `--log-format <fmt>` | `text` | `text` or `json`. |
| `--log-level <lvl>` | `info` | `debug`, `info`, `warn` or `error`. |

Configure with a file, with flags, or both: a flag given on the command line
wins over the same setting in the file. `--token-env` adds a token to the
file's list rather than replacing it. Everything else — named tokens with
namespace restrictions, TLS, `metrics_listen`, `trust_proxy`, the mirror's
allow-list — is only available in the file.

`--config` here names a `registry.yaml`, not a `mockly.yaml`, and has no `-c`
shorthand (`-c` is rejected as an unknown flag).

With no tokens configured the registry starts, read-only, and says so:

```
level=WARN msg="no tokens configured: the registry is read-only (nothing can publish)"
```

`SIGTERM` and `SIGINT` stop accepting connections and let requests in flight
finish (for [`shutdown_grace`](configuration.md), default 30s). A clean drain
exits 0; if requests are still running when the grace period ends, the server
exits non-zero.

## Tokens

The registry authenticates with bearer tokens. A token has a **name** (what
appears in logs and in `mockly auth login` output) and a list of **namespaces
it may publish to**. There are no user accounts.

### `mockly registry token`

Prints a new random token (`mkr_` + 64 hex characters) and its sha256. It
talks to nothing and stores nothing: give the token to whoever publishes, put
the hash in `registry.yaml`.

### Hash or environment variable

The token itself never appears in the config. Each entry identifies it one of
two ways:

```yaml
tokens:
  - name: ci
    sha256: b8038c308701fe55d6f5f9705629a913fc5897e2bc88586f5d90212f4a3aa53e
    publish: ["payments-team", "acme-*"]
  - name: admin
    env: REGISTRY_ADMIN_TOKEN        # the variable holds the token in plain text
    publish: ["*"]
  - name: developers                 # no publish: read-only
    env: REGISTRY_READ_TOKEN
```

| | `sha256` | `env` |
|---|---|---|
| The config holds | the hash — not a usable credential | a variable name |
| The secret lives | only with the publisher | in the registry's environment (e.g. a Kubernetes Secret) |
| Use it when | you can hand out the token once and forget it | your secret manager should own the token |

Any string works as a token; it does not have to come from
`mockly registry token`. A variable named by `env` must be set and non-empty
when the server starts.

### Publish globs

`publish` lists the namespaces a token may publish to, as glob patterns
matched against the namespace (the first segment of `namespace/name`):
`payments-team`, `acme-*`, `*`. Patterns follow Go's `path.Match` (`*`, `?`,
`[a-z]`).

A token with no `publish` list is **read-only**. That only matters on a
[`private`](configuration.md) registry, where reads need a token too; on a
public registry a read-only token grants nothing that anonymous access does
not.

Publishing with a token that lacks the namespace is a 403; with no or an
unknown token, a 401.

### Rotating and revoking

Tokens are read once, at startup. To rotate or revoke one, **edit the config
(or the environment variable) and restart the registry**:

1. `mockly registry token`; add the new hash as a second entry (a different
   `name`) and restart.
2. Move publishers to the new token.
3. Remove the old entry and restart.

Two entries may not share a name or be the same token; the server refuses to
start.

## Storage

Everything the registry writes goes under its storage directory and nowhere
else — no database, no temp files elsewhere — so it runs with a read-only
root filesystem.

```
<storage>/
  v1/packs/<namespace>/<name>/index.json              the pack's version list
  v1/packs/<namespace>/<name>/<tag>/manifest.json
  v1/packs/<namespace>/<name>/<tag>/info.json
  v1/packs/<namespace>/<name>/<tag>/pack.tar.gz
  _staging/                                           uploads in progress; emptied at startup
  _upstream/                                          mirror bookkeeping (mirror mode only)
  .registry.lock                                      the single-writer lock
```

The `v1/` tree is **exactly what is served** under `/v1/packs/…`, byte for
byte. Any static file server (nginx, an object-store bucket, a CDN) pointed at
the storage directory is therefore a working read-only registry.

A version directory is written completely and then renamed into place, and
`index.json` is rewritten last, so a crash never leaves a half-published
version visible. Publishing the same bytes again repairs an interrupted
publish.

### One registry per storage directory

The server takes an exclusive lock on its storage directory. A second
process on the same directory refuses to start:

```
Error: registry: storage /srv/registry-data is in use by another registry process (it holds /srv/registry-data/.registry.lock); only one may run per storage directory
```

Two writers would interleave `index.json` rewrites and lose versions. So:
**one replica**, no rolling update that overlaps old and new, and no second
instance "for availability" on a shared volume. To scale reads, put a cache or
static file servers in front; the served files are immutable per version
(`Cache-Control: public, max-age=31536000, immutable`; `index.json` is
`no-cache`).

### Back up and restore

Back up the **whole storage directory**. Nothing else holds state.

| Path | Needed? |
|---|---|
| `v1/` | **Yes.** The packs. Losing a version that consumers have locked breaks their builds until the identical bytes are published again. |
| `_upstream/` | **Yes, on a mirror.** It records which pack names belong to the upstream; see [Mirror mode](mirror.md#restoring-or-reusing-mirror-storage). |
| `_staging/`, `.registry.lock` | No. Recreated at startup. |

Also keep your `registry.yaml` and the token secrets somewhere; they are not
in the storage directory.

Files are only ever added, never modified in place (apart from `index.json`,
which is replaced atomically), so a file-level copy or snapshot of a running
registry is consistent enough to restore from: at worst the newest version
directory exists without its `index.json` entry, which publishing that version
again repairs. For a copy that is consistent by construction, snapshot the
volume or stop the registry first.

To restore: stop the registry, put the directory back, start it. Restore the
*exact* bytes — a version whose `pack.tar.gz` differs from what consumers'
lockfiles pinned is
[a hard error for them](../packs/using-packs.md#a-changed-digest-is-a-hard-error).

## HTTP endpoints

| Method and path | Auth | Purpose |
|---|---|---|
| `GET /healthz` | none | Liveness: `200 ok` while the process serves. |
| `GET /readyz` | none | Readiness: `200 ok` while the storage directory is writable, else `503`. |
| `GET /metrics` | none | Prometheus metrics. Moves to [`metrics_listen`](configuration.md) when that is set (and is then `404` here). |
| `GET /v1/packs/{namespace}/{name}/index.json` | token if `private` | A pack's version list. |
| `GET /v1/packs/{namespace}/{name}/{tag}/manifest.json` | token if `private` | A version's manifest (footprint and tarball digest). |
| `GET /v1/packs/{namespace}/{name}/{tag}/info.json` | token if `private` | A version's description and mock summary. |
| `GET /v1/packs/{namespace}/{name}/{tag}/pack.tar.gz` | token if `private` | The pack. |
| `PUT /v1/packs/{namespace}/{name}/{tag}` | token with `publish` for the namespace | Publish a version. Body: the `pack.tar.gz`. |
| `GET /v1/search` | token if `private` | Search stored packs. |
| `GET /v1/auth/whoami` | any valid token | Who a token is and what it may publish. Used by `mockly auth login`. |

Tokens are sent as `Authorization: Bearer <token>`. `/healthz`, `/readyz` and
`/metrics` never need one, also on a private registry. `HEAD` works wherever
`GET` does. There is no `DELETE`.

Every error has the same JSON shape, `{"error": "<message>"}`; a 401 carries
`WWW-Authenticate: Bearer realm="mockly-registry"`. `{tag}` must be an exact
semver version — `latest` and ranges are resolved by clients from
`index.json`.

The API is also described as OpenAPI in
[`registry-openapi.yaml`](../registry-openapi.yaml).

### Publish

`PUT /v1/packs/{namespace}/{name}/{tag}` with the tarball as the body.

| Status | When |
|---|---|
| `201` | Created. The body is the served `manifest.json`; `Location` points at it. |
| `200` | The identical tarball was already published. Same body. |
| `400` | Not a valid pack, built for a different name or tag, or `{tag}` is not an exact version. |
| `401` | No token, or an unknown one. |
| `403` | The token may not publish to this namespace. |
| `409` | The version exists with different content — or, on a mirror, the name belongs to the upstream. |
| `413` | Over 64 MiB. |
| `503` | Mirror only: the upstream could not be asked whether it owns the name. |

Authentication, the namespace check and the size check (from
`Content-Length`) all happen before the body is read, so a client that sends
`Expect: 100-continue` — as `mockly publish` does — is refused without
uploading anything. The registry validates the pack fully (see
[What the registry verifies](#what-the-registry-does-and-does-not-verify))
before it stores anything.

### Search

```sh
curl "http://localhost:5000/v1/search?q=payments"
```

```json
{"results":[{"name":"payments-team/payments-api","latest":"1.1.0","published_at":"2026-12-25T01:33:13.901224259Z","versions":3,"description":"Mock of the payments API","license":"MIT","protocols":["http"]}],"total":1}
```

| Parameter | Default | Description |
|---|---|---|
| `q` | empty (everything) | Whitespace-separated terms. Every term must appear (case-insensitively, as a substring) in the pack's name, description, owner, tags or protocols. |
| `limit` | `50` | Page size; at most `200`. |
| `offset` | `0` | Results to skip. |

Results are sorted by name; `total` counts every match. Each entry describes
the pack's latest version. There is no `mockly search` command yet — this
endpoint is the only way to search.

## Logging

Logs go to **stderr**.

- [`log_format`](configuration.md): `text` (default, `key=value`) or `json`
  (one object per line with `time`, `level` and `msg`).
- [`log_level`](configuration.md): `debug`, `info` (default), `warn`, `error`.

Every request produces one access-log line with the message `request`:

```json
{"time":"2026-12-25T01:45:09.468454549Z","level":"INFO","msg":"request","method":"GET","path":"/v1/search","status":200,"bytes":25,"duration":114792,"remote":"10.0.0.7"}
```

| Field | Content |
|---|---|
| `method`, `path` | The request line (no query string). |
| `status` | Response status code. |
| `bytes` | Response body size. |
| `duration` | Time to serve. Nanoseconds in JSON; a duration string (`5.49ms`) in text. |
| `remote` | Client address — see `trust_proxy` below. |
| `token` | The **name** of the token the request authenticated with. Absent for anonymous requests. The token itself is never logged. |

Requests to `/healthz`, `/readyz` and `/metrics` are logged at `debug`, so
probes and scrapes stay out of the log at the default level.

Besides access lines, the registry logs `registry listening` at startup (with
its effective settings), `published` (pack, token name, size, digest),
`mirrored`, mirror failures at `warn`, and `shutting down` /
`shutdown complete`.

**`trust_proxy`.** By default `remote` is the address of the TCP peer — behind
a reverse proxy, that is the proxy. With `trust_proxy: true` it is the **last**
entry of `X-Forwarded-For`, the one the proxy directly in front of the
registry appended (earlier entries are whatever the client claimed). Enable it
only when every request arrives through such a proxy; otherwise clients can
write anything into the log. It affects the log only, never authentication.

## Metrics

`GET /metrics` serves Prometheus text format, without authentication. Set
[`metrics_listen`](configuration.md) to move it to a separate port, so it is
not reachable through whatever exposes the registry publicly.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `mockly_registry_http_requests_total` | counter | `method`, `route`, `status` | Requests served. `route` is the route pattern (e.g. `/v1/packs/{namespace}/{name}/index.json`), or `unmatched`. |
| `mockly_registry_http_request_duration_seconds` | histogram | `method`, `route`, `status` | Time to serve a request. Buckets from 5 ms to 300 s. |
| `mockly_registry_publishes_total` | counter | `result` | Publish requests by outcome: `created`, `unchanged`, `unauthorized`, `forbidden`, `invalid`, `too_large`, `conflict`, `upstream_conflict`, `upstream_unavailable`, `error`. |
| `mockly_registry_mirror_pulls_total` | counter | `result` | Mirror mode: pull-throughs of a version from the upstream — `ok`, `not_found`, `error`. |
| `mockly_registry_uploads_in_flight` | gauge | — | Publish uploads being received right now. |
| `mockly_registry_storage_ready` | gauge | — | `1` if the storage directory is writable (what `/readyz` reports), else `0`. |

Only these are exported — no Go runtime or process metrics. A labelled series
appears once its first event has happened.

Worth alerting on: `mockly_registry_storage_ready == 0`, a rising
`publishes_total{result="error"}`, and on a mirror
`mirror_pulls_total{result="error"}`.

## Security notes

**Reads are public by default.** Anyone who can reach the registry can list,
search and download every pack; only publishing needs a token. Set
`private: true` to require a token for reads and search as well. Health,
readiness and metrics endpoints are always open — keep `/metrics` off the
public hostname with `metrics_listen`.

**Tokens are bearer secrets.** Whoever holds one can use it; there is no
expiry, and revoking means editing the config and restarting. Prefer `sha256`
entries (the config then holds nothing usable), scope `publish` to the
namespaces a publisher needs, give CI its own token, and always serve over
TLS. Tokens are compared in constant time and never logged.

**Namespaces are not owned.** A namespace belongs to whoever holds a token
whose `publish` list matches it. There is no first-come claim and no
per-pack permission.

### What the registry does and does not verify

On publish, the registry **does** verify that the upload:

- is at most 64 MiB, unpacks to at most 256 MiB and has at most 10,000 entries;
- is a gzip'd tar of regular files at safe relative paths — no links, devices,
  absolute paths, `..` or duplicate entries;
- contains `manifest.json`, `info.json` and `CHECKSUMS.sha256`, with every file
  listed and matching its checksum, and the entrypoint present;
- was built for the name and version it is being published as;
- does not replace an existing version with different bytes (including a tag
  differing only in letter case).

It does **not**:

- load the pack's config or check that its mocks are valid, harmless or do
  what the description says — a pack is as trustworthy as its publisher;
- check that the manifest's footprint matches the config (clients refuse to
  install a pack whose bundled manifest differs from the served one, but the
  footprint is computed by the publisher's `mockly pack`);
- scan for secrets in pack files;
- sign anything, or verify signatures.

### Trust on first use, then the lockfile

A client has no independent way to know what a version *should* contain the
first time it resolves it: it trusts the registry (over TLS) and records the
digests in `mockly.lock`. From then on the lock is the authority — every later
download, by anyone using that lockfile, must match byte for byte, and a
registry (or a mirror, or someone on the path) serving anything else is a
[hard error](../packs/using-packs.md#a-changed-digest-is-a-hard-error).

So the guarantee is "the same bytes as when the lock entry was written", not
"the bytes the author intended". Review `mockly.lock` changes like any other
dependency bump, commit the file, and use
[`--frozen-lockfile`](../packs/using-packs.md#-frozen-lockfile) in CI.

On the consuming side, packs are loaded in a
[sandbox](../packs/authoring-packs.md#what-may-be-in-a-pack): no access to
environment variables, no files outside the pack, no writes to disk.
