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

**Platforms.** Run the registry server on Linux or macOS in production. It
builds and runs on Windows, for trying it out, with two limits there:
[`min_free_bytes`](configuration.md#limits) is not enforced and `/readyz`
reports no `free_bytes`/`total_bytes` (free space is not measured); and the
locks on individual files being rewritten only exclude writers in the same
process. The [storage directory lock](#one-registry-per-storage-directory)
(`LockFileEx`) still keeps a second registry process off the directory, so a
single registry is unaffected, but nothing else should write into its storage.

## Quick start

```sh
# 1. Make a token. Keep `token` secret; `sha256` goes in the config.
mockly registry token
```

Your token and hash are different every time. Use your own below, not the
ones shown here.

```
token:  mkr_0000000000000000000000000000000000000000000000000000000000000000
sha256: f040e028ad5a7ce1557333c7eb14206b5aa597e0d716151aff1f7a814f035713
```

```yaml
# registry.yaml
listen: "127.0.0.1:5000"
storage: ./registry-data
tokens:
  - name: ci
    sha256: f040e028ad5a7ce1557333c7eb14206b5aa597e0d716151aff1f7a814f035713   # your sha256 from step 1
    publish: ["payments-team"]
```

```sh
# 2. Serve
mockly registry serve --config registry.yaml
```

```
time=2026-12-25T01:39:01.502Z level=INFO msg="registry listening" addr=127.0.0.1:5000 metrics_addr="" metrics="" storage=/srv/registry-data mirror_of="" private=false tls=false tokens=1 max_connections=1024 max_concurrent_uploads=8
```

```sh
# 3. Publish to it and read from it
TOKEN=mkr_...   # the `token:` line printed in step 1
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
| `--metrics-listen <addr>` | — | Where to serve `/metrics`: `main` (on `--listen`) or an address of its own such as `:9090`. Not served by default. |

Configure with a file, with flags, or both: a flag given on the command line
wins over the same setting in the file. `--token-env` adds a token to the
file's list rather than replacing it. Everything else — named tokens with
namespace restrictions, TLS, `trust_proxy`, the [limits](configuration.md#limits),
the mirror's allow-list — is only available in the file.

`--config` here names a `registry.yaml`, not a `mockly.yaml`, and has no `-c`
shorthand (`-c` is rejected as an unknown flag).

With no tokens configured the registry starts, read-only, and says so:

```
level=WARN msg="no tokens configured: the registry is read-only (nothing can publish)"
```

`SIGTERM` and `SIGINT` stop accepting connections. Uploads still being
received are cut off at once and answered `503` with `Retry-After` (publishing
is idempotent and `mockly publish` retries); an upload that is already in and
being stored is finished. Downloads in progress get
[`shutdown_grace`](configuration.md) (default 30s) to finish, after which their
connections are closed with a warning in the log. The exit status is 0 either
way: a rollout is not an error.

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
    sha256: f040e028ad5a7ce1557333c7eb14206b5aa597e0d716151aff1f7a814f035713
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

### Read scopes

On a **private** registry (`private: true`) a token reads every namespace
unless it has a `read` list. With one, it reads only the namespaces its
`publish` list matches plus those its `read` list matches; `read: []` means
only its publish namespaces. Any other namespace is answered `404` — exactly
what a namespace with nothing in it answers, so names don't leak — and is left
out of `/v1/search` results (and their `total`).

```yaml
private: true
tokens:
  - name: payments-ci
    sha256: <hex>
    publish: ["payments"]
    read: ["shared-*"]        # reads payments and shared-*, nothing else
  - name: everyone
    sha256: <hex>             # no read list: reads every namespace
```

On a public registry anyone reads everything, so `read` has no effect there;
the server logs a warning at startup for every token that sets it.

### Expiry

`expires: 2027-06-30T00:00:00Z` (RFC 3339) makes a token stop working at that
moment: from then on it is answered `401` with an error starting `token
expired`, wherever a token is needed. (On a public registry, a read with an
expired token is an anonymous read, as with any unknown token.) Expiry is
logged at `WARN` when the tokens are loaded and once a day for every token
that expires within 14 days or already has, exported as
`mockly_registry_token_expiry_timestamp_seconds{token}` to alert on, and shown
by `mockly auth login` and `mockly auth status` (from `GET /v1/auth/whoami`,
which returns `expires`). A token with an expiry in the past is not a startup
error, only a warning.

### Admin tokens

`admin: true` allows the registry's administrative operations, which no
`publish` list grants: today, [removing a version](#yank-deprecate-remove)
(`mockly registry remove`). Yanking and deprecating only need `publish` for
the namespace. Give it to as few tokens as possible.

### Rotating and revoking

**Tokens reload without a restart.** On `SIGHUP`, and whenever the content of
the config file or of the [`tokens_file`](configuration.md#tokens_file)
changes (checked every 30 seconds; on Windows, which has no `SIGHUP`, the
check is the only trigger), the server re-reads the tokens — their secrets,
`publish` and `read` lists, `expires` and `admin` — and swaps them in at once:
a removed token is refused by the next request. If the new configuration can't
be used (a malformed hash, a duplicate, a missing `tokens_file`) the tokens in
force are kept and the error is logged. Every other key is read at startup
only: a change to one is logged as needing a restart and ignored. Reloads are
counted in `mockly_registry_config_reloads_total{outcome}` (`success`,
`error`), and `mockly_registry_config_last_reload_success_timestamp_seconds`
says when the last good one was.

An `env:` token's **secret** can't change this way: a running process is never
given a new environment. Its scopes reload, but to rotate the secret itself
use `sha256` entries (or a `tokens_file`) — or restart.

To rotate a token without an outage:

1. `mockly registry token`; add the new hash as a second entry (a different
   `name`) and `kill -HUP` the registry (or wait for the file check).
2. Move publishers to the new token.
3. Remove the old entry; it is refused as soon as the reload happens.

Two entries may not share a name or be the same token, across the config and
the `tokens_file`: the server refuses to start (or, on a reload, keeps the
tokens it has).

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
  _state/v1/packs/<namespace>/<name>/yanks.json       yanks, removals and deprecation (not served)
  .registry.lock                                      the single-writer lock
  .write-probe                                        the storage check's probe file, present for a moment
```

An upload is streamed into `_staging/` and validated from there, never held
in memory, so a 64 MiB publish costs disk space for a moment, not memory.

The `v1/` tree is **exactly what is served** under `/v1/packs/…`, byte for
byte. Any static file server (nginx, an object-store bucket, a CDN) pointed at
the storage directory is therefore a working read-only registry.

A version directory is written completely and then renamed into place, and
`index.json` is rewritten last, so a crash never leaves a half-published
version visible. Publishing the same bytes again repairs an interrupted
publish.

**Reconciling at startup.** Every pack's `index.json` is made to agree with
its version directories when the server starts (and when a read finds an
index visibly damaged). Each pack that needed it is logged as
`reconciled pack`, with counts:

```json
{"level":"ERROR","msg":"reconciled pack","pack":"team/demo","report":"team/demo: corrected the digest listed for 1.0.0","indexed":0,"missing":0,"corrected":1,"damaged":0,"incomplete":0,"index_rewritten":true}
```

`indexed` versions were on disk but not listed, `missing` ones were listed but
are not on disk (they resolve but can't be downloaded until published again),
`corrected` ones were listed with a digest other than their tarball's while
the tarball is exactly the one (size and digest) its own `manifest.json`
names (the index now lists the tarball's; clients that locked the old digest
get a mismatch), `damaged` ones have a tarball that is not the one their
`manifest.json` names (the index keeps the published digest, and downloading
the tarball answers `500` until it is repaired — see below), and
`incomplete` ones were half-written. The line is at `ERROR`
level when anything is `missing`, `corrected` or `damaged` — the storage was
changed behind the registry's back — and at `WARN` otherwise.

**Repairing a damaged version.** Either of these puts the published tarball
back:

- **Re-publish the original tarball** — the exact `pack.tar.gz` that was
  published (its sha256 is the one `index.json` lists for the version), for
  example from the CI artifact of the release or a client's pack cache:
  `mockly publish ./pack.tar.gz -t <host>/<namespace>/<name>:<tag>` (which
  reports it as already published) or a plain `PUT`. The registry replaces
  the stored file under the pack's lock and answers `200`; the version is
  served again at once, with no restart, and
  the log has `repaired damaged version` at `WARN` (the `publishes_total`
  result is `repaired`). `index.json` and `manifest.json` are not touched.
  Any other bytes for the version — including the damaged file itself —
  are still refused with `409`.
- **Restore the file and restart** — put the original `pack.tar.gz` back in
  the version's directory (from a backup) and restart the registry; the
  startup reconcile finds the version intact and serves it again.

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
`no-cache`). On a [private](configuration.md) registry the version files are
`private, max-age=31536000, immutable` instead, so a shared cache does not
keep them and hand them to clients without a token; only a per-client cache
(or a cache in front that authenticates each request itself) helps there.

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
| `GET /healthz` | none | Liveness: `200` with `ok` while the process serves. |
| `GET /readyz` | none | Readiness: whether reads work, with a JSON body — see [below](#readiness). |
| `GET /metrics` | none | Prometheus metrics, only where [`metrics_listen`](configuration.md) says: not served by default (`404`), here with `metrics_listen: main`, or on a listener of its own. |
| `GET /v1/packs/{namespace}/{name}/index.json` | token if `private` | A pack's version list. |
| `GET /v1/packs/{namespace}/{name}/{tag}/manifest.json` | token if `private` | A version's manifest (footprint and tarball digest). |
| `GET /v1/packs/{namespace}/{name}/{tag}/info.json` | token if `private` | A version's description and mock summary. |
| `GET /v1/packs/{namespace}/{name}/{tag}/pack.tar.gz` | token if `private` | The pack. |
| `PUT /v1/packs/{namespace}/{name}/{tag}` | token with `publish` for the namespace | Publish a version. Body: the `pack.tar.gz`. |
| `PUT /v1/packs/{namespace}/{name}/{tag}/yank` | token with `publish` for the namespace | Yank a version. Body (optional): `{"reason": "..."}`. Idempotent; a new reason replaces the old one. |
| `DELETE /v1/packs/{namespace}/{name}/{tag}/yank` | token with `publish` for the namespace | Unyank it. Idempotent. `409` for a removed version. |
| `PUT /v1/packs/{namespace}/{name}/_deprecation` | token with `publish` for the namespace | Deprecate the pack. Body: `{"message": "..."}`. |
| `DELETE /v1/packs/{namespace}/{name}/_deprecation` | token with `publish` for the namespace | Undeprecate it. |
| `DELETE /v1/packs/{namespace}/{name}/{tag}` | [admin](#admin-tokens) token | Remove a version for good. Body: `{"reason": "..."}` (required). See [Yank, deprecate, remove](#yank-deprecate-remove). |
| `GET /v1/search` | token if `private` | Search stored packs. |
| `GET /v1/auth/whoami` | any valid token | Who a token is and what it may publish. Used by `mockly auth login`. |

Tokens are sent as `Authorization: Bearer <token>`. `/healthz`, `/readyz` and
`/metrics` never need one, also on a private registry. `HEAD` works wherever
`GET` does. When `metrics_listen` is an address of its
own, that listener serves `/healthz` and `/readyz` too; it is not subject to
`max_connections`, which makes it the port for probes.

Every error has the same JSON shape, `{"error": "<message>"}`; a 401 carries
`WWW-Authenticate: Bearer realm="mockly-registry"`. `{tag}` must be an exact
semver version — `latest` and ranges are resolved by clients from
`index.json`.

The API is also described as OpenAPI in
[`registry-openapi.yaml`](../registry-openapi.yaml).

### Yank, deprecate, remove

All three answer `200` with `{"pack", "tag", "action", "changed", ...}`;
`changed` is `false` when there was nothing to do. A reason is one line of at
most 200 bytes, a deprecation message at most 1024. Each change is logged as
one `audit` line and counted in `mockly_registry_pack_actions_total`:

```
level=INFO msg=audit action=yank pack=payments-team/payments-api tag=2.3.0 token=ci reason="wrong refund status codes"
```

- **Yank** sets `"yanked": true` and `"yanked_reason"` on the version's
  `index.json` entry. `latest` skips yanked versions (and search shows that
  `latest`; a pack with every version yanked drops out of search). The files
  are still served.
- **Deprecate** sets `"deprecated": {"message", "at"}` on the index.
- **Remove** deletes the version's files and keeps its entry as a tombstone,
  `"removed": true` (and yanked, with the removal's reason). The tag can never
  be published again (`409`), and each of its files answers `410 Gone` with
  the reason. Freed space is counted at once.

These fields are optional additions to `index.json` (no new
`schema_version`): an index without any of them is byte for byte what it was,
and clients older than them ignore them — so **older clients still resolve
yanked versions**; only removal reaches them, as a `410`.

**Where it is recorded.** The durable record is
`<storage>/_state/v1/packs/<namespace>/<name>/yanks.json`, outside the served
`v1/` tree (so storage stays servable by a static file server, which serves
the flags in `index.json` like any other byte). A reconcile — at startup, or
when an index is lost or rebuilt — applies it again, re-creates tombstones and
deletes the files of a removed version that reappear (from a restored backup,
say). Back `_state/` up with the rest of the storage directory.

On a [mirror](mirror.md#yanks-and-removals-upstream), upstream packs are
yanked, deprecated and removed on the upstream; the mirror refuses these
requests with `409`.

### Readiness

`GET /readyz` answers whether **reads work**:

```json
{"status":"ready","storage":{"readable":true,"writable":true,"accepting_publishes":true,"free_bytes":9663676416,"total_bytes":10464022528,"min_free_bytes":268435456}}
```

| `status` | Code | Meaning |
|---|---|---|
| `ready` | `200` | Reads are served and publishes accepted. |
| `degraded` | `200` | Reads are served; publishes are refused — the volume is read-only, full, or has less than [`min_free_bytes`](configuration.md#limits) free. |
| `unavailable` | `503` | The storage directory can't be read. |

A full or read-only volume keeps the registry ready on purpose: every pack can
still be fetched, and taking the only replica out of service would turn a
publish outage into a total one. Alert on the body or on
`mockly_registry_storage_ready` for publishes. `free_bytes` and `total_bytes`
are omitted where they can't be measured. The storage is looked at at most
once a second, however often `/readyz` is asked.

### Publish

`PUT /v1/packs/{namespace}/{name}/{tag}` with the tarball as the body.

| Status | When |
|---|---|
| `201` | Created. The body is the served `manifest.json`; `Location` points at it. |
| `200` | The identical tarball was already published. Same body. |
| `400` | Not a valid pack, or built for a different name or tag; `{tag}` is not an exact version; or the pack is at [`max_versions_per_pack`](configuration.md#limits), or at the 10,000 versions an `index.json` may list (the 10,001st is refused). |
| `401` | No token, or an unknown one. |
| `403` | The token may not publish to this namespace. |
| `408` | The upload was cut off: no byte for 60 seconds, slower than [`min_transfer_rate`](configuration.md#limits), or longer than `max_upload_duration`. |
| `409` | The version exists with different content — or, on a mirror, the name belongs to the upstream. |
| `413` | Over 64 MiB. |
| `429` | Every upload slot is taken (`max_concurrent_uploads`, or `max_concurrent_uploads_per_token`). With `Retry-After`. |
| `503` | The registry is shutting down (with `Retry-After`), or its storage can't be written (it serves reads only); on a mirror, also when the upstream could not be asked whether it owns the name. |
| `507` | No room: the volume would keep less than `min_free_bytes` free, it ran out of space, or the publish would exceed `max_storage_bytes` or `max_namespace_bytes`. |

Everything that can refuse a publish without looking at the upload is checked
before the body is read — the token, the namespace, the size (from
`Content-Length`), the upload slots, the storage and the caps, and on a mirror
the name's owner — so a client that sends `Expect: 100-continue`, as
`mockly publish` does, is refused without uploading anything. (A version that
exists with different content is a `409` only once the upload is in.) The
registry validates the pack fully (see
[What the registry verifies](#what-the-registry-does-and-does-not-verify))
before it stores anything. `mockly publish` retries a `429`, and a `503` that
carries `Retry-After` (the registry is shutting down), up to six attempts in
all, honouring `Retry-After`. A `503` without it (read-only storage, a
mirror's unreachable upstream) is not retried.

### Search

```sh
curl "http://localhost:5000/v1/search?q=payments"
```

```json
{"results":[{"name":"payments-team/payments-api","latest":"1.1.0","published_at":"2026-12-25T01:33:13.901224259Z","versions":3,"description":"Mock of the payments API","license":"MIT","protocols":["http"]}],"total":1}
```

| Parameter | Default | Description |
|---|---|---|
| `q` | empty (everything) | Whitespace-separated terms. Every term must appear (case-insensitively, as a substring) in the pack's name, description, owner, tags or protocols. At most 256 bytes and 8 distinct terms (`400` beyond). |
| `limit` | `50` | Page size; at most `200`. |
| `offset` | `0` | Results to skip. |

Results are sorted by name; `total` counts every match. Each entry describes
the pack's latest version. [`mockly search`](../packs/using-packs.md#find-packs-mockly-search-and-mockly-info)
is the command-line client for this endpoint.

## Logging

Logs go to **stderr**.

- [`log_format`](configuration.md): `text` (default, `key=value`) or `json`
  (one object per line with `time`, `level` and `msg`).
- [`log_level`](configuration.md): `debug`, `info` (default), `warn`, `error`.

Every request produces one access-log line with the message `request`:

```json
{"time":"2026-12-25T01:45:09.468454549Z","level":"INFO","msg":"request","method":"GET","path":"/v1/search","status":200,"bytes":25,"duration_ms":0.114,"remote":"10.0.0.7"}
```

| Field | Content |
|---|---|
| `method`, `path` | The request line (no query string). |
| `status` | Response status code. |
| `bytes` | Response body size. |
| `duration_ms` | Time to serve, in milliseconds (a number, to the microsecond), in both formats. |
| `remote` | Client address — see `trust_proxy` below. |
| `token` | The **name** of the token the request authenticated with. Absent for anonymous requests. The token itself is never logged. |
| `aborted` | Only on a response the server cut off: `idle` (the client took no byte for 60 seconds) or `slow` (below `min_transfer_rate`). |

Requests to `/healthz`, `/readyz` and `/metrics` are logged at `debug`, so
probes and scrapes stay out of the log at the default level.

Besides access lines, the registry logs `registry listening` at startup (with
its effective settings), [`reconciled pack`](#storage) for each pack it had to
repair at startup, `published` (pack, token name, size, digest), `upload cut
off` (with the reason) at `warn`, `mirrored`, mirror failures at `warn`,
storage that can't be written or is below `min_free_bytes` at `error`, and
`shutting down` / `shutdown complete`.

**`trust_proxy`.** By default `remote` is the address of the TCP peer — behind
a reverse proxy, that is the proxy. With `trust_proxy: true` it is the **last**
entry of `X-Forwarded-For`, the one the proxy directly in front of the
registry appended (earlier entries are whatever the client claimed) — if it
is an IP address; anything else there is not logged, and the TCP peer is
logged instead. Enable it only when every request arrives through such a
proxy; otherwise clients can put any address they like into the log. It
affects the log only, never authentication.

## Metrics

`GET /metrics` serves Prometheus text format, without authentication. It is
**not served by default**: set [`metrics_listen`](configuration.md) to an
address of its own (`":9090"`), so it is not reachable through whatever
exposes the registry publicly, or to `main` to serve it on `listen`.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `mockly_registry_http_requests_total` | counter | `method`, `route`, `status` | Requests served on `listen`. `route` is the route pattern (e.g. `/v1/packs/{namespace}/{name}/index.json`), `unmatched`, or `too_long` (a request target over 8 KiB). |
| `mockly_registry_http_request_duration_seconds` | histogram | `method`, `route`, `status` | Time to serve a request. Buckets from 5 ms to 300 s. |
| `mockly_registry_publishes_total` | counter | `result` | Publish requests by outcome: `created`, `unchanged`, `repaired` (200: the published bytes put a [damaged version](#storage) back), `unauthorized`, `forbidden`, `invalid`, `too_large`, `conflict`, `upstream_conflict`, `upstream_unavailable`, `throttled` (429), `timeout` (408), `insufficient_storage` (507: below `min_free_bytes` or out of space), `quota` (507, or 400 for `max_versions_per_pack`: a configured cap), `storage_unavailable` (503: storage can't be written), `shutdown` (503), `error`. |
| `mockly_registry_uploads_throttled_total` | counter | `limit` | Publishes answered `429`, by the limit hit: `server` (`max_concurrent_uploads`) or `token` (`max_concurrent_uploads_per_token`). |
| `mockly_registry_transfers_aborted_total` | counter | `direction`, `reason` | Transfers the server cut off: `direction` `upload` or `download`; `reason` `idle` (no byte for 60s), `slow` (below `min_transfer_rate`), `duration` (over `max_upload_duration`) or `shutdown`. |
| `mockly_registry_connections_rejected_total` | counter | — | Connections closed on arrival because `max_connections` were already open on `listen`. |
| `mockly_registry_connections_open` | gauge | — | Connections open on `listen` (at most `max_connections`). |
| `mockly_registry_uploads_in_flight` | gauge | — | Publishes holding an upload slot (being received or stored). |
| `mockly_registry_mirror_pulls_total` | counter | `result` | Mirror mode: pull-throughs of a version from the upstream — `ok`, `not_found`, `error`. |
| `mockly_registry_mirror_index_lookups_total` | counter | `result` | Mirror mode: upstream `index.json` lookups — `found`, `not_found`, `error`, `throttled`. |
| `mockly_registry_storage_ready` | gauge | — | `1` if the registry is fully operational: the storage directory can be read and written and has at least `min_free_bytes` free, so publishes are accepted. `0` means publishes are refused (or, with `storage_readable` 0, reads fail too). |
| `mockly_registry_storage_readable` | gauge | — | `1` if the storage directory can be read, so packs are served. What `/readyz` reports with its status code. |
| `mockly_registry_storage_writable` | gauge | — | `1` if a file can be created in the storage directory. `0` on a read-only or completely full volume. |
| `mockly_registry_storage_free_bytes` | gauge | — | Bytes available on the storage volume (`0` where that can't be measured). |
| `mockly_registry_storage_total_bytes` | gauge | — | Size of the storage volume (`0` where that can't be measured). |
| `mockly_registry_storage_min_free_bytes` | gauge | — | The configured `min_free_bytes` (`0` if the check is disabled). |
| `mockly_registry_stored_bytes` | gauge | — | Total size of the stored pack tarballs (what `max_storage_bytes` limits). |
| `mockly_registry_packs` | gauge | — | Packs stored. |
| `mockly_registry_versions` | gauge | — | Pack versions stored, as listed by the packs' indexes. |
| `mockly_registry_token_expiry_timestamp_seconds` | gauge | `token` | When each token with an `expires` stops being accepted (Unix time). Tokens without one have no series. |
| `mockly_registry_pack_actions_total` | counter | `action`, `outcome` | Yank, unyank, deprecate, undeprecate and remove requests: `changed`, `unchanged`, `unauthorized`, `forbidden`, `not_found`, `conflict`, `invalid`, `error`. |
| `mockly_registry_config_reloads_total` | counter | `outcome` | Token reloads (`SIGHUP` or a changed config file / `tokens_file`): `success`, or `error` (the tokens in force were kept). |
| `mockly_registry_config_last_reload_success_timestamp_seconds` | gauge | — | When the tokens were last loaded successfully, at startup or by a reload (Unix time). |

Only these are exported — no Go runtime or process metrics. A labelled series
appears once its first event has happened. The storage gauges look at the
volume at most once a second.

Worth alerting on: a token expiring soon
(`mockly_registry_token_expiry_timestamp_seconds - time() < 7*86400`), a
rising `config_reloads_total{outcome="error"}`,
`mockly_registry_storage_readable == 0` (reads fail),
`mockly_registry_storage_ready == 0` (publishes are refused), free space
approaching `storage_min_free_bytes`, a rising
`publishes_total{result="error"}`, and on a mirror
`mirror_pulls_total{result="error"}`. A `reconciled pack` line at `ERROR`
(digests `corrected`, versions `missing` or `damaged`) is only in the log; there is no
metric for it.

## Security notes

**Reads are public by default.** Anyone who can reach the registry can list,
search and download every pack; only publishing needs a token. Set
`private: true` to require a token for reads and search as well. Health,
readiness and metrics endpoints are always open — keep `/metrics` off the
public hostname with `metrics_listen`.

**Tokens are bearer secrets.** Whoever holds one can use it until it
[expires](#expiry), if it has an expiry, or until it is removed and the tokens
are [reloaded](#rotating-and-revoking). Prefer `sha256` entries (the config
then holds nothing usable), scope `publish` (and, on a private registry,
`read`) to the namespaces a token needs, give CI its own token, set `expires`
on tokens handed to people, and always serve over TLS. Tokens are compared in
constant time and never logged.

**Namespaces are not owned.** A namespace belongs to whoever holds a token
whose `publish` list matches it. There is no first-come claim and no
per-pack permission.

### What the registry does and does not verify

On publish, the registry **does** verify that the upload:

- is at most 64 MiB, unpacks to at most 256 MiB and has at most 10,000 entries,
  with a `manifest.json` of at most 256 KiB and an `info.json` of at most
  2 MiB;
- is a gzip'd tar of regular files at safe relative paths — no links, devices,
  absolute paths, `..` or duplicate entries;
- contains `manifest.json`, `info.json` and `CHECKSUMS.sha256`, with every file
  listed and matching its checksum, and the entrypoint present;
- was built for the name and version it is being published as — a name of
  lowercase ASCII letters, digits and `.`, `_`, `-`, and an exact semver
  version without build metadata (`1.0.0+build.5`) or leading zeros (`01.0.0`);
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
