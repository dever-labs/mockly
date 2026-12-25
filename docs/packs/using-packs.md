# Using packs

How to pull published [mock packs](index.md) into a project: declare them,
lock them, and understand what `mockly start` does with them.

## Declare packs in `mockly.yaml`

Add a top-level `packs:` list. Each entry is a reference, plus two optional
[remaps](#remaps-path_prefix-and-port_offset):

```yaml
# mockly.yaml
protocols:
  http:
    enabled: true
    port: 8080
    mocks:
      - id: health
        request:
          method: GET
          path: /health
        response:
          status: 200
          body: ok

packs:
  - ref: mockly-registry.acme.internal/payments-team/payments-api:^2.3.0
  - ref: mockly-registry.acme.internal/orders-team/orders-api:1.4.2
    path_prefix: /orders        # optional
    port_offset: 100            # optional
```

| Field | Type | Description |
|---|---|---|
| `ref` | string, required | The pack reference (below). No two entries may name the same `host/namespace/name`. |
| `path_prefix` | string | Prepended to the paths the pack serves. Must start with `/`. |
| `port_offset` | integer ≥ 0 | Added to every port the pack binds. |

Declaration order matters: when two packs define a mock with the same id, the
**later** entry wins.

There is no `registries:` block. A reference's host segment is the registry.

### Reference syntax

```
[host[:port]/]namespace/name[:tag]
```

| Part | Rules |
|---|---|
| `host[:port]` | The registry. A first segment counts as a host only if it contains a `.` or a `:`, or is exactly `localhost` (the Docker rule). Omitted: the [default registry](#the-default-registry). |
| `namespace`, `name` | Lower-case letters and digits, separated by single `.`, `_` or `-`. Exactly two segments — no deeper paths. |
| `tag` | See the table below. Omitted means `latest`. |

| Tag | Meaning | Example |
|---|---|---|
| exact | That version. Must be full [semver](https://semver.org) — `1.4.2`, not `1.4` or `v1.4.2`. | `:1.4.2` |
| `^` range | Newest version with the same major (`^2.3.0` is `>=2.3.0 <3.0.0`; for `0.x`, the same minor). | `:^2.3.0` |
| `~` range | Newest version with the same major and minor (`~2.3.0` is `>=2.3.0 <2.4.0`). | `:~2.3.0` |
| `latest` or none | Newest published version. | `:latest` |

Ranges and `latest` are resolved by the client against the registry's version
list. A stable version always wins over a pre-release: `1.2.0-rc.1` is only
chosen when no stable version matches (or when the range itself names a
pre-release, e.g. `^1.2.0-rc.1`).

A resolved version is written to [`mockly.lock`](#mocklylock) and reused from
then on; a range does not float on every start.

Invalid references are reported with the index of the offending entry:

```
Error: mockly.yaml: packs[0]: pack: invalid tag "1.0" in reference "team/api:1.0" (expected exact semver, ^range or ~range)
```

### The default registry

A reference without a host — `payments-team/payments-api:^2.3.0` — is resolved
against `mockly-packs.dever.dk`.

Set `MOCKLY_DEFAULT_REGISTRY_HOST` to a `host[:port]` to change that for one
process (for example to a company [mirror](../registry/mirror.md)). An explicit
host in a reference always wins.

> `mockly.lock` records the resolved host. If one developer sets
> `MOCKLY_DEFAULT_REGISTRY_HOST` and another does not, the same host-less
> reference names two different packs and the lock entry of one does not
> satisfy the other. Either set the variable everywhere the project is used
> (including CI), or write the host in the reference.

### Transport

Registries are contacted over **HTTPS**. Plain HTTP is used only for loopback
hosts (`localhost`, `127.0.0.0/8`, `::1`), so a local test registry needs no
certificate. There is no flag to allow plain HTTP for any other host.

`HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` are honoured. Downloads have no
overall time limit; a transfer that makes no progress for 60 seconds is
aborted.

## `mockly fetch`

`mockly start` downloads whatever is missing on its own, so fetching is never a
required step. `mockly fetch` does the same resolve → check → download → verify
work without starting any servers — useful as a build step with network access
ahead of a run without it.

```sh
mockly fetch
```

```
  localhost:5000/payments-team/payments-api ^1.0.0 → 1.0.0  sha256-73080a2a70fd1fb49c2efc2d9a7f7a66fa8cfd41e7f84969cd74bb31f63902c0
```

Each line is `reference`, the tag as written, the version it resolved to, and
the tarball digest. Packs already pinned in `mockly.lock` are not re-resolved.
With no packs declared it prints `No packs declared in mockly.yaml.` and exits 0.

Like every command, it reads `./mockly.yaml` unless `-c/--config` says
otherwise.

### Fetch a specific pack: `mockly fetch <ref>`

```sh
mockly fetch mockly-registry.acme.internal/payments-team/payments-api:2.3.0
```

Downloads and verifies that pack and records it in `mockly.lock`, **without**
touching `mockly.yaml` — a way to look at a pack before depending on it. Such
packs are not merged into your config, so they are not conflict-checked.

If the reference names a pack that `mockly.yaml` already declares, it is only
cached; the project stays pinned to what it declares:

```
  localhost:5055/payments-team/payments-api 1.0.0 → 1.0.0  sha256-97311d9c10304614de86338af127bee056e48662afe5c6d1c7382e3cd0ae2718
  localhost:5055/payments-team/payments-api is declared in mockly.yaml: cached only, mockly.lock is unchanged (pass --save to switch to this ref)
```

### Add a pack to the project: `--save`

```sh
mockly fetch mockly-registry.acme.internal/payments-team/payments-api:^2.3.0 --save
```

Fetches the pack **and** adds it to the `packs:` list of `mockly.yaml`
(creating the list, or the file, if needed). If the pack is already declared,
its `ref` is replaced and its remaps are kept. Comments and unrelated keys in
`mockly.yaml` are preserved.

Because the pack now becomes part of the project, it is checked for
[conflicts](#conflicts) against your config and the other declared packs
first. If anything fails, neither `mockly.yaml` nor `mockly.lock` is changed.

## `mockly update`

`mockly update` is the **only** command that moves a locked pack to a newer
version. It re-resolves each declared tag or range to the newest matching
version, downloads and verifies it, and rewrites the lock entries.

```sh
mockly update                                              # every declared pack
mockly update mockly-registry.acme.internal/payments-team/payments-api   # just this one
```

```
  localhost:5055/acme-test/users-a ^1.0.0: 1.0.0 → 1.1.0
  localhost:5055/acme-test/orders 1.0.0: 1.0.0 (up to date)
```

An argument must name a pack declared in `packs:` and is matched by
`host/namespace/name` — a host-less argument means the default registry, so
name the host if the declared reference has one.

To move to a version outside the declared range, edit the tag in `mockly.yaml`
(or use `mockly fetch <ref> --save`); the next `mockly start` or `mockly fetch`
sees that the tag no longer matches the lock and resolves it again.

## `mockly.lock`

`mockly.lock` is written next to the main `mockly.yaml` the first time packs
are resolved. **Commit it.** It holds no secrets — only references and digests.

```yaml
version: 1
packs:
    - ref: localhost:5000/payments-team/payments-api
      tag: ^1.0.0
      resolved_tag: 1.0.0
      integrity: sha256-73080a2a70fd1fb49c2efc2d9a7f7a66fa8cfd41e7f84969cd74bb31f63902c0
      manifest_integrity: sha256-7bca868b0aef24640b9159607dbcde16dac8f5999cce4ede77e770fee8166baf
```

| Field | What is pinned |
|---|---|
| `ref` | `host/namespace/name`, host always written out. |
| `tag` | The tag exactly as written in `mockly.yaml` (`""` when none was written). |
| `resolved_tag` | The concrete version in use. |
| `integrity` | sha256 of `pack.tar.gz`. |
| `manifest_integrity` | sha256 of the `manifest.json` the registry served. |

How the lock is used:

- A declared pack whose `tag` matches its lock entry is used as locked. It is
  never re-resolved by `mockly start` or `mockly fetch`.
- A declared pack with no entry, or whose tag was edited in `mockly.yaml`, is
  resolved and its entry (re)written.
- Everything downloaded is verified against the lock: the manifest against
  `manifest_integrity`, the tarball against `integrity`.
- Entries for packs that `mockly.yaml` does not declare (left by an ad-hoc
  `mockly fetch <ref>`) are ignored.
- The file is only rewritten when something changed, so `mockly start` works
  from a read-only directory once the lock is up to date.
- A config with no `packs:` never reads `mockly.lock` at all.

### A changed digest is a hard error

Published versions are immutable. If the registry serves different content for
a version than the lock recorded, Mockly stops:

```
Error: pack: localhost:5055/payments-team/payments-api:1.3.0 changed on the registry: mockly.lock pins pack.tar.gz sha256-e11531b6…, but the registry now serves sha256-19bb45d6… — published versions are immutable, so the registry's content was replaced or is being tampered with; if the change is expected, delete this pack's entry from mockly.lock and run again
```

That message is what `mockly update` (or a re-resolve after editing a tag)
reports. On a plain `mockly start` or `mockly fetch` with the pack missing from
the cache, the same situation surfaces as one of:

```
Error: pack: …:1.3.0 manifest.json does not match mockly.lock: pack: integrity mismatch: expected sha256-0d59ee5d…, got sha256-a8222c99…
Error: pack: …:1.3.0 manifest names a different tarball than mockly.lock pins
```

What to do:

1. Treat it as a possible supply-chain incident until you know otherwise. Ask
   whoever runs the registry whether the version was re-published (a registry
   run by `mockly registry serve` refuses that; it takes someone editing its
   storage).
2. If the change is legitimate, delete that pack's entry from `mockly.lock`,
   run `mockly fetch`, review the diff of `mockly.lock`, and commit it.

If the pack is still in the local cache, `mockly start` keeps working from the
cached copy without contacting the registry — so one machine may be unaffected
while a clean CI runner fails.

## The cache

Verified packs are extracted into a cache keyed by tarball digest, shared by
every project on the machine:

```
<cache>/packs/<sha256>/     downloaded packs: the pack's files, manifest.json, info.json, CHECKSUMS.sha256
<cache>/builds/…            tarballs built by `mockly pack` (see Authoring packs)
```

`<cache>` is `$MOCKLY_CACHE_DIR` if set, otherwise `mockly` under the user
cache directory (`~/.cache/mockly` on Linux, or `$XDG_CACHE_HOME/mockly`;
`~/Library/Caches/mockly` on macOS; `%LocalAppData%\mockly` on Windows). With
neither `MOCKLY_CACHE_DIR` nor a home directory, pack commands fail with
`pack: locating user cache dir`.

A pack that is both locked and cached is loaded **without any network
access** — the registry can be down.

The cache is verified when a pack is stored and trusted afterwards (the same
model as Go's module cache); [`--frozen-lockfile`](#-frozen-lockfile) re-checks
it. Treat the directory as read-only.

`mockly cache` has one subcommand:

```sh
mockly cache clean
```

```
Removed /home/dev/.cache/mockly/packs
Removed /home/dev/.cache/mockly/builds
```

It removes **both** downloaded packs and locally built tarballs. There is no
command to list, verify or selectively prune the cache.

## How packs merge into `mockly start`

`mockly start` loads your config, installs the declared packs, merges them in
and then starts as if you had written one big config. Nothing in the startup
banner says that packs were merged; warnings from the merge are printed to
stderr as `warn: …` lines.

### What is merged

- Each pack's **protocols** (mocks and other lists) and **scenarios**.
- A pack's `mockly:` block (UI and management API ports) is ignored — those
  are always yours.
- A protocol your config does not declare is taken from the pack, settings and
  all. A protocol you declare with `enabled: false` stays off, with a warning:

    ```
    warn: localhost:5055/acme-test/orders:1.0.0: the local config disables http, so the pack's http mocks are not served
    ```

- When a pack lands on a protocol server that already exists, the server's
  settings come from whoever declared the protocol first (your config, else
  the earliest pack). Settings the pack sets differently are ignored with a
  warning.

### Precedence

Mocks are matched up by `id`, per protocol:

1. **Local wins.** A mock in your config replaces a pack's mock with the same
   id.
2. **Between packs, the later one wins** — the pack declared further down the
   `packs:` list.

Every override is reported:

```
warn: http mock "get-order" from localhost:5055/acme-test/orders2:1.0.0 overrides the one from localhost:5055/acme-test/orders:1.0.0
```

The same rule applies to scenarios (by id) and to lists keyed by name instead
of id (AMQP exchanges). Lists with neither (users, bindings, …) are appended
to, minus exact duplicates. Mocks without an id are always added.

**An overriding local HTTP mock moves to the pack's listener.** If a pack
serves `get-order` on port 8081 and your config (HTTP on 8080) defines a mock
with the id `get-order`, your mock is served on **8081**, in place of the
pack's — otherwise the route would silently vanish from the port the pack's
clients use.

```
warn: http mock "get-order" from local config takes the place of the one from localhost:5055/acme-test/orders:1.0.0 and is served on its port 8081 (set listener: on the local mock to serve it elsewhere)
```

A local mock that sets `listener:` itself stays where it says.

### Ports and listeners

Mockly runs **one server per protocol**. A pack therefore has to line up with
what is already there:

- **Same protocol, same port** — the pack shares the server.
- **HTTP on a different port** — the pack gets its own named listener,
  `pack-<name>` (`pack-<name>-<listener>` for the pack's own extra listeners).
  A pack on 8081 next to your HTTP server on 8080 just works.
- **Any other protocol on a different port** — an error; use `port_offset` to
  line the ports up.
- **Two different protocols on one port** — an error.

### Conflicts

There are two kinds, detected at different moments. Both are checked by
`mockly start`, `mockly fetch`, `mockly fetch <ref> --save` and
`mockly update`, always before `mockly.lock` is written and before any server
starts.

**Port conflicts — before anything large is downloaded.** Each version's
`manifest.json` (about 1 KB) lists the ports the pack binds. Mockly fetches
the manifests, applies `port_offset`, and checks them against your config —
including the management API port and, when enabled, the UI port, after
`--api-port`/`--ui-port` are applied.

```
Error: pack: port 8080 conflict: localhost:5055/acme-test/redis-on-8080:1.0.0 wants it for redis, but local config already binds it for http
Error: pack: graphql conflict: localhost:5055/acme-test/gql:1.0.0 wants it on port 8086, but local config serves it on port 8090 — Mockly runs one graphql server, so use port_offset to line the ports up
```

**Surface conflicts — after download, when the packs are loaded.** Two mocks
from *different sources* that claim the same HTTP or WebSocket path, gRPC
method or GraphQL operation on the same port are an error — unless they share
an id, in which case one simply overrides the other.

```
Error: pack: http conflict on port 8080: path "/health" is claimed by both local config (mock "health") and localhost:5055/acme-test/health-clash:1.0.0 (mock "pack-health"); remap the pack with path_prefix or port_offset, or give the two mocks the same id so that one replaces the other
```

The comparison is on the path pattern as written, not on what it could match:
`/users/{id}` and `/users/*` from two packs are not reported. One source may
define several mocks on a path (`GET` and `POST /pay`).

By then the tarball is in the cache, but the lock is left alone.

Three ways out of a conflict: a [remap](#remaps-path_prefix-and-port_offset),
overriding the mock by id in your own config, or changing your own ports.

### TLS

TLS has to agree wherever a pack shares a port:

- TLS on one side only is an **error** — one side's clients could not connect.

    ```
    Error: localhost:5055/acme-test/orders:1.0.0 expects http on port 8081 without TLS, but local config serves that port with TLS; give the pack a port_offset so it gets its own listener, or make the two agree
    ```

- TLS on both sides with different settings (another certificate) is a
  **warning**; the port keeps the settings it already had.

For HTTP this is per port, so `port_offset` gives the pack a listener of its
own with its own TLS setting. A pack's certificate and key must be files
bundled in the pack.

### Remaps: `path_prefix` and `port_offset`

Remaps change where a pack is served without editing the pack.

**`port_offset: N`** adds `N` to:

- the port of **every protocol** the pack enables;
- the ports of the pack's named HTTP listeners;
- FTP's `passive_port_start`.

It cannot be negative. To line a pack up with a server of yours on a *lower*
port, move your port instead.

**`path_prefix: /p`** moves the pack's paths under `/p`. It applies to exactly
three things:

| Protocol | What moves |
|---|---|
| HTTP | Every mock's path — see the table below. |
| WebSocket | Every mock's `path`. |
| GraphQL | The endpoint path (`/graphql` becomes `/p/graphql`). |

It does **not** apply to gRPC methods or to any other protocol; for those, use
`port_offset`.

How each kind of HTTP path is rewritten (taken from a running instance with
`path_prefix: /p`):

| Pack's mock | Becomes | Notes |
|---|---|---|
| `path: /a` | `path: /p/a` | Literal, `{param}` and `*` segments simply get the prefix. |
| `path: /files/*` | `path: /p/files/*` | |
| no `path` at all, or `path: "*"` (catch-all) | `path: /p/*` | Matches everything under the prefix, and nothing outside it. |
| `path_regex: ^/items/[0-9]+$` | `path_regex: ^/p(?-m:/items/[0-9]+$)` | The regex is anchored to the prefix; the `^` moves to just after it. |
| `path_regex: widgets` (unanchored) | `path_regex: ^/p(?s:.*)(?:widgets)` | Still matches anywhere, but only under the prefix. |
| a `path_regex` with `^` in the middle | error | A `^` that is not at the start of the expression (or of a top-level alternative) cannot be moved. |

A path that cannot be moved is an error rather than a mock that keeps answering
outside the prefix:

```
Error: pack localhost:5055/acme-test/regex-bad:1.0.0: path_prefix "/p" can't be applied to http mock "bad": regex "a|(b^c)": "^" is only supported at the start of the expression (or of a top-level alternative)
```

**The GraphQL restriction.** Mockly serves a single GraphQL endpoint, so every
source — your config and every pack — must end up on the same port *and* the
same path. `path_prefix` on a GraphQL pack therefore only works when that pack
is the only GraphQL source; otherwise it is an error, not a remap:

```
Error: pack: graphql conflict: localhost:5055/acme-test/gql:1.0.0's GraphQL endpoint cannot be remapped to "/p/graphql" (path_prefix "/p") while local config serves GraphQL at "/graphql" on port 8086 — Mockly serves a single GraphQL endpoint, so every source must use the same path
```

### `--watch` and packs

With `mockly start --watch`, a reload re-merges the packs **from
`mockly.lock` and the local cache only**. A running Mockly never resolves
versions, never downloads and never writes the lock.

- Editing your own mocks reloads as usual; pack mocks stay.
- Changing a `path_prefix`, or removing a pack, takes effect on reload as far
  as mocks go. The usual `--watch` limit applies: ports, listeners and
  protocols are fixed at startup, so a `port_offset` change — or removing the
  pack that an HTTP port came from — needs a restart.
- Adding a pack, or changing a tag, fails the reload and the previous config
  keeps serving:

    ```
    error: config reload failed, keeping previous config: pack: localhost:5055/acme-test/paths:1.0.0 is not pinned in mockly.lock: a running mockly never resolves or fetches packs, so restart it (or run `mockly fetch` and save the config again)
    ```

  Run `mockly fetch` in another terminal (it updates the lock and the cache),
  then save the config again — or restart.

See [Hot-reload with `--watch`](../getting-started/configuration.md#hot-reload-with-watch)
for what a reload can and cannot change.

## `--frozen-lockfile`

```sh
mockly start --frozen-lockfile
```

Strict mode, meant for CI. What it **guarantees**:

- **The lock exists and covers every declared pack.** A missing `mockly.lock`,
  a declared pack without an entry, or a tag in `mockly.yaml` that differs from
  the locked `tag` fails the start:

    ```
    Error: pack: mockly.lock is missing (run `mockly start` once to create it, then commit it)
    Error: pack: mockly.yaml tag for localhost:5055/payments-team/payments-api is "^1.0.0" but mockly.lock pins ""
    ```

- **No version is resolved** — the registry's version list is never consulted,
  so a new release cannot change what runs.
- **`mockly.lock` is never written.**
- **Cached packs are re-verified.** Every file of a cached pack is re-hashed
  against the pack's own checksum file (`CHECKSUMS.sha256`, kept in the cache
  directory); a changed, added or removed file fails the start:

    ```
    Error: pack: localhost:5055/payments-team/payments-api:1.3.0: the cached copy in /home/dev/.cache/mockly/packs/e11531b6… no longer matches what was downloaded (pack: checksum mismatch for "fixtures/payment.json"); run `mockly cache clean` to fetch it again
    ```

  Without the flag, the same edited cache entry is served as is.

What it does **not** do:

- **It is not an offline mode.** A locked pack that is missing from the cache
  is still downloaded (and verified against the lock's `manifest_integrity`
  and `integrity`). A cold CI runner needs network access and, for a private
  registry, a token. Pre-warm the cache (`mockly fetch`, or a restored CI
  cache) if the run must not touch the network.
- **It does not re-check the tarball digest of a cached pack.** The tarball is
  not kept; the checksum file was verified against the lock's digest when the
  pack was stored. A change that rewrites both a file *and* its line in
  `CHECKSUMS.sha256` is not detected, and the cache's own `manifest.json` /
  `info.json` copies are not covered.
- **It does not notice extra lock entries.** Entries for packs that are no
  longer declared are ignored, not reported.
- **It does not change `--watch` reloads**, which never resolve, download or
  write the lock in any mode.
- It does nothing at all for a config with no `packs:`.

The flag exists on `mockly start` only; `mockly fetch` has no equivalent.

## Using packs in CI

A typical job:

```yaml
# GitHub Actions
- name: Start Mockly with packs
  env:
    MOCKLY_REGISTRY_TOKEN_MOCKLY_REGISTRY_ACME_INTERNAL: ${{ secrets.MOCKLY_REGISTRY_TOKEN }}
    MOCKLY_CACHE_DIR: ${{ runner.temp }}/mockly-cache
  run: |
    mockly start --frozen-lockfile &
    until curl -sf http://localhost:9091/api/protocols; do sleep 1; done
```

- Commit `mockly.lock` and start with `--frozen-lockfile`, so CI runs exactly
  what was reviewed and fails when someone edits `packs:` without updating the
  lock.
- Set `MOCKLY_CACHE_DIR` to a directory your CI caches between runs if you
  want to avoid the downloads; key the CI cache on `mockly.lock`.

### Tokens: `MOCKLY_REGISTRY_TOKEN_<HOST>`

Public registries need nothing. For a registry that requires a token, set an
environment variable named after the registry host instead of running
`mockly auth login`. It always takes precedence over a stored session, and
needs no home directory.

The name is `MOCKLY_REGISTRY_TOKEN_` followed by the host, upper-cased, with
**every character that is not a letter or digit replaced by `_`** (a trailing
dot on the hostname is dropped first):

| Host in the reference | Variable |
|---|---|
| `mockly-packs.dever.dk` | `MOCKLY_REGISTRY_TOKEN_MOCKLY_PACKS_DEVER_DK` |
| `mockly-registry.acme.internal:5000` | `MOCKLY_REGISTRY_TOKEN_MOCKLY_REGISTRY_ACME_INTERNAL_5000` |
| `localhost:5055` | `MOCKLY_REGISTRY_TOKEN_LOCALHOST_5055` |

When a registry answers 401, the error names the variable to set:

```
Error: pack: http://localhost:5056/v1/packs/payments-team/payments-api/index.json: 401 this registry is private; a token is required — localhost:5056 requires authentication; run `mockly auth login localhost:5056` or set MOCKLY_REGISTRY_TOKEN_LOCALHOST_5056
```

**One variable must not stand for two hosts.** Because `.`, `-` and `:` all
become `_`, different hosts can share a name — `packs.acme.com` and
`packs-acme.com`, for instance. If such a variable is set and the project
(its declared packs plus the default registry host) involves both hosts,
Mockly refuses to send the token to either, before making any request:

```
Error: pack: refusing to send a registry token: MOCKLY_REGISTRY_TOKEN_PACKS_ACME_COM is set but stands for packs-acme.com and packs.acme.com — unset it and use `mockly auth login <host>` for the registry it is meant for
```

The default registry host is always part of that check, so
`MOCKLY_REGISTRY_TOKEN_MOCKLY_PACKS_DEVER_DK` is refused in any project that
also references a look-alike such as `mockly.packs.dever.dk`. The way out is a
stored session ([`mockly auth login`](authoring-packs.md#mockly-auth)), which
is keyed by the exact host.

### Read-only mounts

`mockly start` writes in two places: `mockly.lock` (only when it changed) and
the cache.

- **Config directory mounted read-only** (a ConfigMap, a `:ro` bind mount):
  works as long as the committed `mockly.lock` is up to date — it is then not
  rewritten. If it is missing or stale, a plain `mockly start` fails with
  `pack: writing mockly.lock: … permission denied`; `--frozen-lockfile` fails
  earlier with the drift message instead.
- **Read-only root filesystem**: point `MOCKLY_CACHE_DIR` at a writable volume
  (or a pre-populated one — a fully cached, locked project writes nothing).
- **No home directory**: set `MOCKLY_CACHE_DIR`. Tokens from the environment
  work without one; a missing session store is simply "no session".
