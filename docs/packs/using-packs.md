# Using packs

How to pull published [mock packs](index.md) into a project: declare them,
lock them, and understand what `mockly start` does with them.

## Declare packs in `mockly.yaml`

Add a top-level `packs:` list. Each entry is a reference, plus two optional
[remaps](#remaps-path_prefix-and-port_offset) and the
[capabilities](#capabilities-allow) you grant the pack:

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
    allow: [webhooks]           # optional
```

| Field | Type | Description |
|---|---|---|
| `ref` | string, required | The pack reference (below). No two entries may name the same `host/namespace/name`. |
| `path_prefix` | string | Confines the paths the pack serves to this prefix. One or more literal segments such as `/orders` or `/api/v2`: letters, digits, `-`, `_`, `.` and `~`, no trailing `/`. |
| `port_offset` | integer, 0–65534 | Added to every port the pack binds. |
| `allow` | list of strings | What the pack may do beyond answering requests: `webhooks`, `snmp-traps`, `local-network`, `global-faults`. See [Capabilities](#capabilities-allow). |

An entry is read strictly: an unknown key is an error, not a remap silently
not applied:

```
Error: parsing config "mockly.yaml": line 3: unknown key "prefix" in a packs: entry (known keys: ref, path_prefix, port_offset, allow)
```

Declaration order matters: when two packs define a mock with the same id (on
a [shared protocol](#shared-and-one-source-protocols)), the **later** entry wins.

There is no `registries:` block. A reference's host segment is the registry.

### Reference syntax

```
[host[:port]/]namespace/name[:tag]
```

| Part | Rules |
|---|---|
| `host[:port]` | The registry. A first segment counts as a host only if it contains a `.` or a `:`, or is exactly `localhost` (the Docker rule). Omitted: the [default registry](#the-default-registry). |
| `namespace`, `name` | Lower-case ASCII letters and digits, separated by single `.`, `_` or `-`; at most 128 characters each. Exactly two segments — no deeper paths. |
| `tag` | See the table below. Omitted means `latest`. |

| Tag | Meaning | Example |
|---|---|---|
| exact | That version. Must be full [semver](https://semver.org) — `1.4.2`, not `1.4` or `v1.4.2` — without leading zeros (`01.0.0`) and without build metadata (`1.0.0+build.5`). | `:1.4.2` |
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
Error: mockly.yaml: packs[0]: pack: invalid tag "1.0.0+build.5" in reference "team/api:1.0.0+build.5": build metadata ("+...") is not allowed in a pack version: versions differing only in build metadata would be the same version
```

A version has exactly one spelling, so `1.0.0` and `1.0.0+build.5` can never
be two different packs.

### The default registry

A reference without a host — `payments-team/payments-api:^2.3.0` — is resolved
against `mockly-packs.dever.dk`.

Set `MOCKLY_DEFAULT_REGISTRY_HOST` to a `host[:port]` to change that for one
process (for example to a company [mirror](../registry/mirror.md)). An explicit
host in a reference always wins.

> `mockly.lock` records the resolved host. If one developer sets
> `MOCKLY_DEFAULT_REGISTRY_HOST` and another does not, the same host-less
> reference means two different registries. Mockly does not quietly resolve
> the pack again from the other one; it stops:
>
> ```
> Error: pack: payments-team/payments-api is declared without a registry host, which now means mockly-packs.dever.dk (the built-in default registry), but mockly.lock pins it from packs.acme.internal. Refusing to resolve it from a different registry than the one that was locked: set MOCKLY_DEFAULT_REGISTRY_HOST=packs.acme.internal to use the locked one, or write the host in the ref (packs.acme.internal/payments-team/payments-api) so it no longer depends on the default; to switch registries on purpose, remove the packs.acme.internal/payments-team/payments-api entry from mockly.lock
> ```
>
> Either set the variable everywhere the project is used (including CI), or
> write the host in the reference.

### Transport

Registries are contacted over **HTTPS**. Plain HTTP is used only for loopback
hosts (`localhost`, `127.0.0.0/8`, `::1`), so a local test registry needs no
certificate. There is no flag to allow plain HTTP for any other host.

`HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` are honoured. Downloads have no
overall time limit. A transfer that makes no progress for 60 seconds is
aborted, and so is one that averages less than 16 KiB/s over a two-minute
window. `MOCKLY_REGISTRY_MIN_RATE` sets that minimum in bytes per second (`0`
turns the rule off) for a link that really is that slow.

## Find packs: `mockly search` and `mockly info`

```sh
mockly search payments                                   # the default registry
mockly search --registry mockly-registry.acme.internal payments http
```

```
PACK                                                      LATEST  PUBLISHED          DESCRIPTION
mockly-registry.acme.internal/payments-team/payments-api  1.1.0   2026-12-25 01:33Z  Mock of the payments API
```

`mockly search` queries the registry's [`GET /v1/search`](../registry/index.md#search):
every word must appear in a pack's name, description, owner, tags or
protocols; with no words, every pack is listed. One line per pack, describing
its latest version. `--limit` (default 50, at most 200) and `--offset` page
through the results. A registry that serves only static files has no search
endpoint, and the command says so.

```sh
mockly info mockly-registry.acme.internal/payments-team/payments-api:^1.0.0
```

```
mockly-registry.acme.internal/payments-team/payments-api
  Mock of the payments API

  latest:              1.1.0
  ^1.0.0 resolves to:  1.1.0
  described:           1.1.0
  license:             MIT
  mocks:               4 http

versions (3):
  1.1.0  2026-12-25 01:33Z  sha256-73080a2a…  ← ^1.0.0
  1.0.1  2026-12-20 09:12Z  sha256-1d8e0f6c…
  1.0.0  2026-12-18 14:02Z  sha256-97311d9c…
```

`mockly info` reads the pack's `index.json` and the `info.json` of one
version: every published version (newest first) with its publish time and
tarball digest — the `integrity` `mockly.lock` would pin — and the
description, license, owner, tags and mocks of the version the reference
resolves to. With a tag or range it shows which version that is today, which
is what `mockly fetch` would pin for it; with none, the latest version is
described. If nothing matches the range, the versions are still listed and
the command exits non-zero. Nothing is downloaded or cached, and
`mockly.lock` is not read.

Both take `--json` for a machine-readable result, and both send the
registry's token like any other request, so a `private` registry can be
searched with a [token](#tokens-mockly_registry_token_host). Text from the
registry is printed with control characters replaced.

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

When an existing `mockly.lock` changes, each change is printed to stderr, for
example `note: mockly.lock: pinned localhost:5055/acme-test/hooks at 1.0.0`.

Lock entries of packs that `packs:` no longer declares — a pack you removed
from `mockly.yaml`, or an entry an earlier Mockly recorded for an ad-hoc
`mockly fetch <ref>` — are dropped, so `mockly.lock` pins exactly what is
declared: `note: mockly.lock: dropped localhost:5055/acme-test/old (1.0.0),
which mockly.yaml does not declare`. `mockly update` and `mockly fetch <ref>
--save` do the same; `mockly start` leaves such entries alone (it never
writes the lock just to tidy it).

Like every command, it reads `./mockly.yaml` unless `-c/--config` says
otherwise.

### Fetch a specific pack: `mockly fetch <ref>`

```sh
mockly fetch mockly-registry.acme.internal/payments-team/payments-api:2.3.0
```

Downloads and verifies that pack into the cache **without** touching
`mockly.yaml` or `mockly.lock` — a way to look at a pack before depending on
it. Such packs are not merged into your config, so they are not
conflict-checked. To pin it, add it to the project with [`--save`](#add-a-pack-to-the-project-save).

```
  localhost:5055/payments-team/payments-api 1.0.0 → 1.0.0  sha256-97311d9c10304614de86338af127bee056e48662afe5c6d1c7382e3cd0ae2718
  localhost:5055/payments-team/payments-api is not declared in mockly.yaml: cached only, not pinned in mockly.lock (pass --save to add it)
```

If the reference names a pack that `mockly.yaml` already declares, the project
stays pinned to what it declares:

```
  localhost:5055/payments-team/payments-api is declared in mockly.yaml: cached only, mockly.lock is unchanged (pass --save to switch to this ref)
```

Earlier versions recorded an undeclared pack in `mockly.lock` as an
"untracked extra". Nothing ever read those entries; the next `mockly fetch`
or `mockly update` drops them.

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

A pack that had no lock entry yet is shown as `<ref> <tag> → <version> (new)`.

An argument must name a pack declared in `packs:` and is matched by
`host/namespace/name` — a host-less argument means the default registry, so
name the host if the declared reference has one.

To move to a version outside the declared range, edit the tag in `mockly.yaml`
(or use `mockly fetch <ref> --save`); the next `mockly start` or `mockly fetch`
sees that the tag no longer matches the lock and resolves it again.

## Yanked and deprecated packs

A pack's publisher can [yank](authoring-packs.md#yanking-deprecating-and-removing)
a version, deprecate the whole pack, and a registry operator can remove a
version. What that does to you:

| | A range or `latest` | An exact tag | A `mockly.lock` entry |
|---|---|---|---|
| **Yanked** | skips it | resolves to it, with a warning | used, with a warning when the pack is downloaded; `mockly update` moves off it |
| **Removed** | skips it | fails, with the reason | fails when it has to be downloaded (`410` and the reason); a copy in your cache keeps working |
| **Deprecated pack** | resolves as before, with a warning | same | same, when the pack is downloaded |

```
warning: localhost:5055/payments-team/payments-api:2.3.0 is pinned in mockly.lock but was yanked: wrong refund status codes; use 2.3.1 — move to another version (`mockly update`, or edit the tag)
warning: payments-team/payments-api is deprecated: use payments-team/payments-v2
```

A pack that is pinned in `mockly.lock` and already in the cache needs no
request at all, so nothing is said about it; the warning appears the next time
it is downloaded (a cold CI runner, `mockly update`). `--frozen-lockfile` never
fails on a yanked version. To fail on one — and check on every start, cache or
not, at the cost of one `index.json` request per pack — use

```sh
mockly start --deny-yanked
```

**Older clients** (from before yanking existed) ignore the marks: they still
resolve ranges and `latest` to yanked versions. Only a removed version is
refused to them too, when its files are requested.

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
# End of mockly.lock. mockly refuses a lock without this line (a truncated one).
end: true
```

| Field | What is pinned |
|---|---|
| `ref` | `host/namespace/name`, host always written out. |
| `tag` | The tag exactly as written in `mockly.yaml` (`""` when none was written). |
| `resolved_tag` | The concrete version in use. |
| `integrity` | sha256 of `pack.tar.gz`. |
| `manifest_integrity` | sha256 of the `manifest.json` the registry served. |
| `end: true` | Required, and required to be the last entry. It is how a lock that was cut short is told from one that pins fewer packs. |

A pack's `allow:` list is not in the lock. Capabilities are your local
policy, not pinned content: changing them is not drift, for
`--frozen-lockfile` either.

How the lock is used:

- A declared pack whose `tag` matches its lock entry is used as locked. It is
  never re-resolved by `mockly start` or `mockly fetch`.
- A declared pack with no entry, or whose tag was edited in `mockly.yaml`, is
  resolved and its entry (re)written.
- Everything downloaded is verified against the lock: the manifest against
  `manifest_integrity`, the tarball against `integrity`.
- Entries for packs that `mockly.yaml` does not declare (a pack removed from
  `packs:`, or an ad-hoc `mockly fetch <ref>` by an earlier Mockly) are
  ignored by `mockly start`, reported by `--frozen-lockfile`, and dropped by
  `mockly fetch` and `mockly update`.
- The file is only rewritten when something changed, so `mockly start` works
  from a read-only directory once the lock is up to date. It is written
  atomically, so a crash leaves the previous lock.
- A config with no `packs:` never reads `mockly.lock` at all.

### A damaged lock is an error

A `mockly.lock` that exists must be complete. An empty file, one that does not
end with `end: true`, an unknown or repeated key, or an entry with a missing or
malformed field stops every command that reads it — it is never read as a
lock that pins less, which would quietly move the lost packs to the newest
version:

```
Error: pack: mockly.lock is incomplete: it does not end with the line `end: true`, so it was cut short (or written by a pre-release mockly) — restore it from version control, or delete it and run `mockly fetch` to resolve and pin the declared packs again
Error: pack: mockly.lock is empty: it exists but pins nothing (it was emptied, or never written) — restore it from version control, or delete it and run `mockly fetch` to resolve and pin the declared packs again
```

Only a config that declares no packs ignores the file, whatever is in it.

### A changed digest is a hard error

Published versions are immutable. If the registry serves different content for
a version than the lock recorded, Mockly stops:

```
Error: pack: localhost:5055/payments-team/payments-api:1.3.0 changed on the registry: mockly.lock pins pack.tar.gz sha256-e11531b6…, but the registry now serves sha256-19bb45d6… — published versions are immutable, so the registry's content was replaced or is being tampered with; if the change is expected, delete this pack's entry from mockly.lock and run again
```

Every command that can notice says it the same way — `mockly start` or
`mockly fetch` with the pack missing from the cache, `--frozen-lockfile`,
`mockly update`, `mockly fetch <ref>`; the file named is the one that differs
(`manifest.json` or `pack.tar.gz`).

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

A pack whose manifest sets `mockly_min_version` above the running Mockly is
refused: `pack: <pack> requires mockly 1.4.0 or newer, but this is mockly 1.3.2
— upgrade mockly to use this pack`. A development build (one that does not know
its release version) does not enforce it.

## The cache

Verified packs are extracted into a cache keyed by tarball digest, shared by
every project on the machine:

```
<cache>/packs/<sha256>/pack.tar.gz    a downloaded pack's tarball, exactly as verified
<cache>/packs/<sha256>/content/…      its files, plus manifest.json, info.json, CHECKSUMS.sha256
<cache>/builds/…                      tarballs built by `mockly pack` (see Authoring packs)
<cache>/locks/…                       held while an entry is written
<cache>/snapshots/…                   private copies used by `--frozen-lockfile`
```

The tarball is kept because it is what `mockly.lock`'s `integrity` is the
digest of, so an entry can be checked against the lock at any time. An entry
written by an earlier Mockly without it counts as not cached and is
downloaded again.

`<cache>` is `$MOCKLY_CACHE_DIR` if set, otherwise `mockly` under the user
cache directory (`~/.cache/mockly` on Linux, or `$XDG_CACHE_HOME/mockly`;
`~/Library/Caches/mockly` on macOS; `%LocalAppData%\mockly` on Windows). With
neither `MOCKLY_CACHE_DIR` nor a home directory, pack commands fail with
`pack: locating user cache dir`.

A pack that is both locked and cached is loaded **without any network
access** — the registry can be down.

The cache is verified when a pack is stored and trusted afterwards (the same
model as Go's module cache); [`--frozen-lockfile`](#-frozen-lockfile) re-checks
it. Treat the directory as read-only. Packs are downloaded straight to disk,
never held in memory.

### `mockly cache list`

```sh
mockly cache list
```

```
PACK                        VERSION  DIGEST                                                                   SIZE
payments-team/payments-api  1.1.0    sha256-73080a2a70fd1fb49c2efc2d9a7f7a66fa8cfd41e7f84969cd74bb31f63902c0  14.2 KiB
payments-team/payments-api  1.0.0    sha256-97311d9c10304614de86338af127bee056e48662afe5c6d1c7382e3cd0ae2718  13.9 KiB

2 pack(s), 28.1 KiB
```

One line per downloaded pack: name and version (from the pack's bundled
manifest), the tarball digest it is stored under — the `integrity`
`mockly.lock` pins — and its size on disk, tarball and extracted files
together. Packs are listed by `namespace/name`, without a host: the cache is
keyed by digest and shared by every registry. An entry that can't be used
(damaged, or written by an earlier Mockly) is listed as `(unusable entry)`;
it is downloaded again when needed. `--json` prints the list as JSON.

### `mockly cache verify`

```sh
mockly cache verify
mockly cache verify --remove
```

Checks every cached pack the way [`--frozen-lockfile`](#-frozen-lockfile)
checks the packs it uses: the kept tarball must still have its digest, and
the extracted files must be exactly its content. Corrupt entries are listed
and the command exits non-zero:

```
corrupt  payments-team/payments-api:1.0.0 (sha256-97311d9c…): cached files: "fixtures/payment.json" does not match the tarball
Error: 1 of 2 cached pack(s) are corrupt; run `mockly cache verify --remove` to remove them
```

With `--remove` they are deleted instead and the command succeeds; each is
downloaded again, and verified against `mockly.lock`, the next time it is
needed.

### `mockly cache clean`

```sh
mockly cache clean
```

```
Removed /home/dev/.cache/mockly/packs
Removed /home/dev/.cache/mockly/builds
Removed /home/dev/.cache/mockly/locks
```

It removes downloaded packs, locally built tarballs and the cache's lock
files. It leaves `snapshots/` alone: those copies belong to running
`mockly start --frozen-lockfile` processes and go when they exit. Don't run it
while another `mockly` is fetching packs.

With references, only those packs are removed:

```sh
mockly cache clean payments-team/payments-api                 # every cached version
mockly cache clean payments-team/payments-api:^1.0.0          # the versions in the range
```

```
Removed payments-team/payments-api 1.0.0 (sha256-97311d9c…, 13.9 KiB)
Removed build localhost:5055/payments-team/payments-api:1.0.0 (/home/dev/.cache/mockly/builds/localhost:5055/payments-team/payments-api/1.0.0/pack.tar.gz)
Removed 2 item(s); they are downloaded (or built) again when needed.
```

A reference without a tag matches every version, an exact tag that version,
and a `^`/`~` range the versions in it. Downloaded packs are matched by
`namespace/name` (the cache doesn't record the registry), and tarballs in the
local build store by the full reference, host included.

## How packs merge into `mockly start`

`mockly start` loads your config, installs the declared packs, merges them in
and then starts as if you had written one big config. A pack is third-party
content, so the merge has one overriding rule: **a pack never changes where,
whether or how one of your mocks answers**, and never answers a request that
your config or another pack already answers.

The banner has one line per pack, saying what it contributes; warnings from
the merge are printed to stderr as `warn: …` lines first:

```
warn: http mock "get-order" from local config overrides the one from localhost:5055/acme-test/orders:1.0.0, and stays where local config defines it (GET /orders/{id} on port 8080): GET /orders/{id} on port 8081 is no longer answered by this id, so add a mock for it if you still need one there
→ Pack              localhost:5055/acme-test/orders:1.0.0: 1 http mock, 1 overridden
→ Pack              localhost:5055/acme-test/mqtt:1.0.0: no mocks served; own servers, with the pack's settings: mqtt on :11883
→ Pack              localhost:5055/acme-test/hooks:1.0.0: 1 http mock; 1 webhook disabled (allow with allow: [webhooks])
→ HTTP mock server  on :8080
→ MQTT broker       on :11883
```

`mockly config validate` merges the packs the same way, from `mockly.lock` and
the cache only, and prints the same summary (`with pack …: …`).

### What is merged

- Each pack's **protocols** (mocks and other entries) and **scenarios**.
- A pack's `mockly:` block (UI and management API ports) is ignored — those
  are always yours.
- A protocol you declare with `enabled: false` stays off, with a warning:

    ```
    warn: localhost:5055/acme-test/orders:1.0.0: the local config disables http, so the pack's http mocks are not served
    ```

- What a pack may do besides answering requests — webhooks, SNMP traps,
  protocol-wide faults — is off unless you [allow](#capabilities-allow) it.

### Shared and one-source protocols

How a pack's protocol is served depends on the protocol.

**HTTP, WebSocket, gRPC, GraphQL and CoAP** can be shared: Mockly can tell
exactly which requests each mock answers, so mocks from several sources can be
served by one server.

- A pack on the **port of an existing server** adds its mocks to that server,
  and only its mocks. The server's settings are your config's; each setting
  the pack sets differently is ignored, with a warning. TLS on one side only,
  or a different GraphQL endpoint path, cannot work and is an error (below).
- **HTTP on another port** becomes a named listener of the HTTP server,
  `pack-<name>` (`pack-<name>-<listener>` for the pack's own extra listeners).
  A pack on 8081 next to your HTTP server on 8080 just works.
- WebSocket, gRPC, GraphQL or CoAP **on another port** runs as the pack's own
  server.
- A shared protocol **you do not declare** is served with the first pack's
  settings, until a second source shares that server: then it falls back to
  the defaults, with a warning, because a shared server is configured by your
  config alone. Declare the protocol yourself to set them.

**Every other protocol** (Redis, MQTT, NATS, AMQP, Kafka, SMTP, SNMP, FTP,
TCP, …) serves the entries of **one source only**: which entry answers there is
up to the server's own matching, which Mockly cannot check for overlaps.

- On a port nobody else uses for it, the pack's whole protocol block —
  settings, users, exchanges, entries — runs as a server of its own, with the
  pack's settings. The banner lists it (`own servers, with the pack's
  settings: mqtt on :11883`).
- On the port where another source uses the same protocol, it is an error:

    ```
    Error: pack: mqtt conflict on port 11883: both local config and localhost:5055/acme-test/mqtt:1.0.0 define mqtt entries for it. For mqtt, a server serves the entries of one source only: which entry answers a request there is up to the server's own matching, which Mockly cannot check for overlaps, so two sources are never mixed on it (sharing a server, and overriding a mock by giving it the same id, is only supported for HTTP, WebSocket, gRPC, GraphQL and CoAP). Give the pack its own port with port_offset on its packs: entry — it then runs its own mqtt server, with its own settings — or remove mqtt from one of the two
    ```

Two different protocols on one port, or two packs running their own server on
one port, are errors too.

### Precedence

On the shared protocols, mocks are matched up by `id`, per protocol:

1. **Local wins.** A mock in your config replaces a pack's mock with the same
   id.
2. **Between packs, the later one wins** — the pack declared further down the
   `packs:` list.

The winner is served exactly as and where its source defines it. An override
never moves a mock: if a pack serves `get-order` on port 8081 and your config
(HTTP on 8080) defines `get-order` too, your mock answers on **8080**, and
port 8081 no longer has a `get-order`. The warning says so, so you can add a
mock there if you still need one:

```
warn: http mock "get-order" from local config overrides the one from localhost:5055/acme-test/orders:1.0.0, and stays where local config defines it (GET /orders/{id} on port 8080): GET /orders/{id} on port 8081 is no longer answered by this id, so add a mock for it if you still need one there
```

When both are in the same place, the warning is just
`http mock "get-order" from <winner> overrides the one from <loser>`.

Every entry of a pack has an id (see
[Authoring packs](authoring-packs.md#what-may-be-in-a-pack)), so every
pack mock can be overridden.

**Scenarios are kept per source**, never merged by id: a pack's scenario and
one of yours may share an id. A pack's scenario may only patch the pack's own
mocks; a patch for a mock the pack no longer serves (you override the id, or
the protocol is disabled) is dropped, with a warning.

**Order.** Your mocks come first, in file order, then each pack's in
declaration order. Since sources never answer the same request, order only
matters within a source, where it is the source's own.

### Conflicts

There are two kinds, detected at different moments. Both are checked by
`mockly start`, `mockly fetch`, `mockly fetch <ref> --save`, `mockly update`
and `mockly config validate`, always before `mockly.lock` is written and
before any server starts.

**Port conflicts — before anything large is downloaded.** Each version's
`manifest.json` (about 1 KB) lists the ports the pack binds. Mockly fetches
the manifests, applies `port_offset`, and checks them against your config —
including the management API port (which also serves the web UI), after
`--api-port` is applied.

```
Error: pack: port 8080 conflict: localhost:5055/acme-test/redis-on-8080:1.0.0 wants it for redis, but local config already binds it for http
Error: pack: graphql conflict: localhost:5055/acme-test/gql:1.0.0 serves GraphQL at "/graphql", but local config serves it at "/gql" on port 8086 — a GraphQL server has a single endpoint, so every source on the port must use the same path (or give the pack a port_offset: it then runs a GraphQL server of its own)
```

An FTP passive port range moves with `port_offset` too. Its ports are not
claimed one by one: the FTP server skips ports in use, so another server
inside the range is not a conflict.

**Surface conflicts — when the packs are loaded.** On a shared server, no two
mocks from *different sources* may be able to answer the same request —
unless they share an id, in which case one simply overrides the other.

| Protocol | Same request means |
|---|---|
| HTTP, WebSocket, CoAP | The paths overlap: equal literals, a literal that a pattern matches (`/users/42` and `/users/{id}`), two patterns some path fits (`/users/{id}` and `/users/*`), or anything within reach of a regex or a match-all. |
| gRPC | The same method (or `*`). |
| GraphQL | An operation both would match. |

```
Error: pack: http conflict on port 8080: path "/health" is claimed by both local config (mock "health") and localhost:5055/acme-test/clash:1.0.0 (mock "pack-health"). Two sources may not answer the same requests: give the pack a path_prefix (its mocks then answer only under that prefix) or a port_offset (it then gets a port of its own), or give the two mocks the same id so that one replaces the other (the local config's wins, else the later pack's)
```

Where an overlap can't be ruled out it is reported: the check may refuse a
harmless combination, never allow a harmful one. Mocks from the same source
are never checked against each other — one source may define `GET` and
`POST /pay`, or a catch-all behind its own specific mocks.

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

Remaps change where a pack is served without editing the pack. Nothing of
yours is ever moved.

**`port_offset: N`** adds `N` to:

- the port of **every protocol** the pack enables;
- the ports of the pack's named HTTP listeners;
- FTP's passive port range (`passive_port_start`).

It cannot be negative, and a port moved past 65535 is an error. To line a pack
up with a server of yours on a *lower* port, move your port instead.

**`path_prefix: /p`** confines everything the pack serves to `/p`:

| Protocol | What happens |
|---|---|
| HTTP, CoAP | Every mock answers only under the prefix. The pack's own pattern — literal, `{param}`, `*`, match-all or regex — is matched against the rest of the path, after the prefix is stripped. |
| WebSocket | The prefix is put in front of every mock's `path`. |
| GraphQL | The prefix is put in front of the endpoint path (`/graphql` becomes `/p/graphql`). |

With `path_prefix: /p` (taken from a running instance):

| Pack's mock | Answers | Does not answer |
|---|---|---|
| `path: /a` | `/p/a` | `/a` |
| `path_regex: ^/items/[0-9]+$` | `/p/items/12` | `/items/12` |
| `path_regex: widgets` (unanchored) | `/p/x/widgets` | `/widgets` |
| no `path` (match-all) | `/p`, `/p/`, `/p/zz` | `/pz`, `/zz` |

A prefix matches whole segments: `/pay` never answers `/payments`. The
management API lists each mock's `effective_path` (`/p/a`, `/p + re:widgets`,
`/p/*`).

A pack that also serves a protocol without paths (gRPC, Redis, MQTT, …) can't
be given a `path_prefix` at all, since the prefix would confine only part of
it:

```
Error: pack localhost:5055/acme-test/mixed:1.0.0: path_prefix "/p" can't be applied to all of the pack: it also serves grpc, which has no paths to put a prefix on (path_prefix applies to http, websocket, coap and the graphql endpoint). Use port_offset instead, which moves every server of the pack to a port of its own
```

**The GraphQL restriction.** A GraphQL server has a single endpoint, so every
source on a port must use the same path. `path_prefix` on a GraphQL pack that
shares a port with another GraphQL source is therefore an error, not a remap;
give it a `port_offset` and it runs a GraphQL server of its own:

```
Error: pack: graphql conflict: localhost:5055/acme-test/gql:1.0.0's GraphQL endpoint cannot be remapped to "/p/graphql" (path_prefix "/p") while local config serves GraphQL at "/graphql" on port 8086 — a GraphQL server has a single endpoint, so every source on the port must use the same path (or give the pack a port_offset: it then runs a GraphQL server of its own)
```

### Capabilities: `allow`

At request time a pack's mocks produce their own responses and nothing else,
unless its `packs:` entry allows more:

| Capability | Without it | With it |
|---|---|---|
| `webhooks` | The pack's webhooks are removed. | They fire, to **public addresses only**. |
| `snmp-traps` | The pack's SNMP traps are removed. | They are sent, to **public addresses only**. |
| `local-network` | — | The pack's allowed webhooks and SNMP traps may also reach this machine (Mockly's own management API included), loopback, link-local and private addresses. Only valid together with `webhooks` or `snmp-traps`. |
| `global-faults` | Protocol-wide `faults` are removed from the pack's scenarios. | They apply while the scenario is active — to every mock of that protocol, yours and other packs' included. |

```yaml
packs:
  - ref: localhost:5055/acme-test/hooks:1.0.0
    allow: [webhooks, local-network]
```

The pack's banner line says what came of it: `1 webhook disabled (allow with
allow: [webhooks])`, `1 webhook allowed, to public addresses only`, `1 webhook
allowed, to any address`, and the same for `SNMP traps` and for `protocol-wide
faults of N scenarios`. Something disabled is also a `warn:` line.

"Public" is judged on the address the connection is made to, after name
resolution. A refused send names the way out:

```
blocked: SNMP trap "link-down" of pack localhost:5055/acme-test/traps to 127.0.0.1:11162: error establishing connection to host: dial udp :0->127.0.0.1:11162: may not connect to 127.0.0.1 (loopback); allow it with allow: [snmp-traps, local-network] on the pack's entry in packs:
```

A refused webhook is recorded in the webhook log as `blocked: webhook of pack
<pack> may not connect to <address> (<reason>); allow it with allow:
[webhooks, local-network] on the pack's entry in packs:`.

An unknown capability, or `local-network` alone, is an error:

```
Error: mockly.yaml: packs[0] (mockly-packs.dever.dk/team/api): allow: "local-network" only widens what the pack's webhooks and SNMP traps may reach, so it needs "webhooks" or "snmp-traps" as well
```

### Packs at runtime: the management API

A pack's mocks, scenarios and SNMP traps are read-only through the
[management API](../reference/management-api.md): changing or deleting one is
a `409` naming the pack. Override a mock by id in your own config instead.

Everything kept per mock is kept per source, so a pack's mock and one of yours
may share an id (a pack on a port of its own):

- `{mockId}` in `/api/calls/http/{mockId}`, its `/wait` and its `DELETE`, and
  a `?matched_id=` filter on `/api/logs`, address **your** mock. A pack's
  mock needs `?pack=<host/namespace/name>` too (no version, URL-encoded).
  `DELETE` of one mock's calls resets only that mock's count.
- Log entries of a pack's mock carry `matched_source`; `/api/streams` entries
  carry `source`. Pushing to or closing a stream by `mock_id` needs `?pack=`
  for a pack's mock.
- A pack's scenario is activated with `?pack=`, or
  `mockly scenario activate <id> --pack <host/namespace/name>`.
- Each pack has a state namespace of its own (`/api/state?pack=…`;
  `/api/state/namespaces` lists them).

A `?pack=` that names no loaded pack is a `404` that lists the loaded ones.
In the [client libraries](../clients/index.md), the call, wait, clear-calls,
log, scenario and state helpers of every driver and Testcontainers module take
an optional pack, sent as `?pack=`. The drivers and Testcontainers modules can
also start Mockly with packs declared — with `port_offset`, `path_prefix` and
`allow` — a project's `mockly.lock`, `--frozen-lockfile`/`--offline` and
registry tokens, and each has a helper that turns a reference into the
`host/namespace/name` that `?pack=` takes: see
[Starting with mock packs](../clients/index.md#starting-with-mock-packs).

### `--watch` and packs

With `mockly start --watch`, a reload re-merges the packs **from
`mockly.lock` and the local cache only**. A running Mockly never resolves
versions, never downloads and never writes the lock. It doesn't read the
packs' `index.json` either, so `--deny-yanked` is checked when Mockly starts,
not on reloads. `mockly.lock` is one of the watched files.

A reload is applied only when all it changes is mocks: editing your own mocks,
adding or removing a pinned and cached pack whose mocks go onto servers that
are already running, or changing a pack's `path_prefix`. Anything that is only
read at startup is refused, and the previous config keeps serving:

- what Mockly listens on — a `port_offset` change, a pack that brings or
  takes away a server or HTTP listener of its own;
- whose a server is — a pack that declared a protocol nobody else declares;
- a pack's `allow:` list. A running instance keeps the capabilities it was
  started with until it restarts.

```
error: config reload not applied, keeping previous config: the change needs a restart, because it changes settings that are only read at startup (changed: packs[localhost:5055/acme-test/hooks].allow)
```

Adding a pack that is not pinned yet, or changing a tag, fails the reload:

```
error: config reload failed, keeping previous config: pack: localhost:5055/acme-test/orders:1.0.0 is not pinned in mockly.lock: a running mockly never resolves or fetches packs, so restart it (or run `mockly fetch` and save the config again)
```

Run `mockly fetch` in another terminal: it updates the lock and the cache, and
the change to `mockly.lock` reloads the config. Or restart.

See [Hot-reload with `--watch`](../getting-started/configuration.md#hot-reload-with-watch)
for what a reload can and cannot change.

## `--frozen-lockfile`

```sh
mockly start --frozen-lockfile
mockly config validate --frozen-lockfile
```

Strict mode, meant for CI. What it **guarantees**:

- **The lock exists, is complete and covers every declared pack.** A missing
  or empty `mockly.lock`, a declared pack without an entry, or a tag in
  `mockly.yaml` that differs from the locked `tag` fails the start:

    ```
    Error: pack: mockly.lock is missing (run `mockly start` once to create it, then commit it)
    Error: pack: mockly.lock is empty: it pins none of the 1 pack(s) mockly.yaml declares (run `mockly fetch` to fill it in, then commit it)
    Error: pack: mockly.yaml tag for localhost:5055/payments-team/payments-api is "1.0.0" but mockly.lock pins "^1.0.0"
    ```

- **No version is resolved** — the registry's version list is never used to
  pick a version, so a new release cannot change what runs. (When a pack has
  to be downloaded anyway, the list is read for
  [yank and deprecation warnings](#yanked-and-deprecated-packs) only.)
- **A yanked version does not fail it.** A locked version that was yanked is
  used, with a warning; add `--deny-yanked` to fail instead. A version that
  was *removed* from the registry fails a start that has to download it, with
  the registry's reason.
- **`mockly.lock` is never written.**
- **Every pack is verified against the lock, cached ones included.** The
  cached tarball must still have the digest the lock pins, and the files
  extracted from it must be exactly its content — a changed, added or removed
  file fails the start:

    ```
    Error: pack: localhost:5055/payments-team/payments-api:1.0.0: the cached copy in /home/dev/.cache/mockly/packs/5052339433902ea67b222885a79f51b6c3018195bef0eeb2fb0ec180ce7d51ab is not what mockly.lock pins as sha256-5052339433902ea67b222885a79f51b6c3018195bef0eeb2fb0ec180ce7d51ab (cached files: "fixtures/payment.json" does not match the tarball); it was modified after it was downloaded — run `mockly cache clean` to fetch it again
    ```

  Without the flag, the same edited cache entry is served as is.
- **Packs are served from private copies.** Each pack is extracted, in the
  same pass that checks its digest, into a directory of its own under
  `<cache>/snapshots/` that only your user can read, and loaded from there,
  so nothing that changes the shared cache afterwards reaches a running
  instance. The copies are kept until Mockly shuts down; under `--watch`, a
  config that a reload replaced keeps its copies for one more minute, for
  requests still reading its files. On shutdown Mockly waits up to 10 seconds
  for the servers to stop before it removes them. Copies left by a process
  that crashed are removed by the next frozen start.

`mockly config validate --frozen-lockfile` holds the packs to the same rules,
offline: where a frozen start would download a pack missing from the cache,
validation fails and says to run `mockly fetch`.

What it does **not** do:

- **It is not an offline mode on its own.** A locked pack that is missing
  from the cache is still downloaded (and verified against the lock's
  `manifest_integrity` and `integrity`). A cold CI runner needs network access
  and, for a private registry, a token. Add [`--offline`](#-offline) for a
  run that must not touch the network.
- **It does not fail on extra lock entries.** An entry for a pack that
  `packs:` does not declare is reported as a warning and otherwise ignored:

    ```
    note: warning: mockly.lock pins localhost:5055/acme-test/old, which mockly.yaml does not declare; it is ignored — run `mockly fetch` to drop it from mockly.lock
    ```

  It is not an error because earlier versions of `mockly fetch <ref>` wrote
  such entries, and a lock committed with one must keep passing. Run
  `mockly fetch` once and commit the result to clear the warning.
- **It does not look at `allow:`**, which the lock does not record.
- It does nothing at all for a config with no `packs:`.

With `--watch`, every reload is held to the lock the same way.

## `--offline`

```sh
mockly fetch --offline
mockly start --offline
mockly start --frozen-lockfile --offline
```

With `--offline`, packs are taken from `mockly.lock` and the local cache only;
nothing is resolved, downloaded or sent to a registry, and `mockly.lock` is
not written. A pack that is not pinned in the lock, or pinned but not in the
cache, fails the command and is named:

```
Error: pack: localhost:5055/payments-team/payments-api:1.0.0 is not in the local cache: --offline never uses the network, so run `mockly fetch` without --offline first (or restore the cache)
Error: pack: localhost:5055/payments-team/payments-api:^1.0.0 is not pinned in mockly.lock: --offline never uses the network, so run `mockly fetch` without --offline first (or restore the cache)
```

- `mockly fetch --offline` checks, without starting anything, that a later
  offline start will find every declared pack. With `<ref>` arguments it
  checks those packs (which must be declared, since only those are pinned).
  It can't be combined with `--save`.
- `mockly start --offline --frozen-lockfile` is the guaranteed no-network CI
  run: the lock must match `packs:` exactly, every pack must be cached, and
  each is verified against the lock's digests. Restore the cache from a
  previous job, or fill it with `mockly fetch` in a step that has network
  access.
- A running `mockly start --watch` is always offline when it reloads, with or
  without the flag, and `mockly config validate` never uses the network
  either.

There is no environment variable for it; pass the flag.

## Using packs in CI

A typical job:

```yaml
# GitHub Actions
- name: Start Mockly with packs
  env:
    MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL: ${{ secrets.MOCKLY_REGISTRY_TOKEN }}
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
- If the job must not reach the registry at all, run
  `mockly start --frozen-lockfile --offline` against a restored cache (see
  [`--offline`](#-offline)).

### Tokens: `MOCKLY_REGISTRY_TOKEN_<HOST>`

Public registries need nothing. For a registry that requires a token, set an
environment variable named after the registry host instead of running
`mockly auth login`. It always takes precedence over a stored session, and
needs no home directory.

The name is `MOCKLY_REGISTRY_TOKEN_` followed by the host, upper-cased, with
`.` written as `_`, `-` as `__` and the `:` before a port as `___` (a trailing
dot on the hostname is dropped first):

| Host in the reference | Variable |
|---|---|
| `mockly-packs.dever.dk` (the default registry) | `MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK` |
| `mockly-registry.acme.internal:5000` | `MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000` |
| `localhost:5055` | `MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055` |

Two different hosts never share a variable — `packs.acme.com` is
`MOCKLY_REGISTRY_TOKEN_PACKS_ACME_COM` and `packs-acme.com` is
`MOCKLY_REGISTRY_TOKEN_PACKS__ACME_COM` — so a token set for one registry is
never sent to a look-alike. Letter case, a trailing dot and leading zeros of
a port don't make a different variable. `mockly auth status` prints the exact
name for each host, and lists a `MOCKLY_REGISTRY_TOKEN_*` variable that
stands for no valid host as one that Mockly ignores.

When a registry answers 401, the error names the variable to set:

```
Error: pack: http://localhost:5056/v1/packs/payments-team/payments-api/index.json: 401 this registry is private; a token is required — localhost:5056 requires authentication; run `mockly auth login localhost:5056` or set MOCKLY_REGISTRY_TOKEN_LOCALHOST___5056
```

### Read-only mounts

`mockly start` writes in two places: `mockly.lock` (only when it changed) and
the cache — with `--frozen-lockfile` always the cache, for its
[private copies](#-frozen-lockfile).

- **Config directory mounted read-only** (a ConfigMap, a `:ro` bind mount):
  works as long as the committed `mockly.lock` is up to date — it is then not
  rewritten. If it is missing or stale, a plain `mockly start` fails with
  `pack: writing mockly.lock: … permission denied`; `--frozen-lockfile` fails
  earlier with the drift message instead.
- **Read-only root filesystem**: point `MOCKLY_CACHE_DIR` at a writable volume.
  A plain `mockly start` of a fully cached, locked project writes nothing, so
  a pre-populated read-only cache works for it; `--frozen-lockfile` needs the
  cache writable, and otherwise fails with `making a private copy of the pack
  … mkdir …/snapshots: permission denied`.
- **No home directory**: set `MOCKLY_CACHE_DIR`. Tokens from the environment
  work without one; a missing session store is simply "no session".
