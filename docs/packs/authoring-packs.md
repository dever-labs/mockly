# Authoring packs

How to turn a Mockly config into a [mock pack](index.md) and publish it.

The workflow mirrors Docker's: `mockly new` scaffolds a source directory,
`mockly pack -t <ref>` builds it (no network), `mockly publish <ref>` uploads
it.

## Scaffold a pack with `mockly new`

```sh
mockly new ./payments-api
```

```
Scaffolded mock pack in ./payments-api
  pack.yaml
  mockly.yaml

Next: edit the files, then build with
  mockly pack ./payments-api -t <host/namespace/name:tag>
```

It creates the directory if needed and writes two files:

- `pack.yaml` — the pack's metadata and file allow-list;
- `mockly.yaml` — the *entrypoint*: an ordinary Mockly config with one example
  HTTP mock.

`--from-preset <name>` seeds the entrypoint from a bundled
[preset](../presets.md) and fills `pack.yaml` from the preset's description —
a one-command migration from a preset to a pack:

```sh
mockly new ./keycloak-pack --from-preset keycloak
```

**An existing config becomes a pack.** In a directory that has a
`mockly.yaml` and no `pack.yaml`, `mockly new` writes only `pack.yaml` and
leaves `mockly.yaml` exactly as it is (not with `--from-preset`, which has an
entrypoint of its own to write):

```sh
mockly new .
```

```
Turned the existing mockly.yaml in . into a mock pack
  pack.yaml (new)
  mockly.yaml (existing, left unchanged)

Next: list the files mockly.yaml refers to (body files, certificates, schemas) under include: in pack.yaml, then build with
  mockly pack . -t <host/namespace/name:tag>
```

Nothing is overwritten. If the directory already has a `pack.yaml`, or a
`mockly.yaml` the command would have to write, it stops and names them:

```
Error: refusing to overwrite existing file(s): ex/pack.yaml, ex/mockly.yaml (pass --force to replace them, or scaffold into an empty directory)
```

`--force` replaces both files with a fresh scaffold (a symlink with one of
those names is replaced itself, never written through). A failed run removes
what it created.

## `pack.yaml`

```yaml
# pack.yaml
description: Mock of the payments API
license: MIT
owner: payments-team
tags:
  - payments

# entrypoint: mockly.yaml      # the default

include:
  - fixtures/**
  - specs/openapi.yaml
```

| Field | Type | Default | Description |
|---|---|---|---|
| `description` | string | — | One line describing the pack. Shown in registry search. |
| `license` | string | — | License identifier, e.g. `MIT`. |
| `owner` | string | — | Free-form owning team. Advisory metadata only; it grants nothing. |
| `tags` | list of strings | — | Search keywords. |
| `entrypoint` | string | `mockly.yaml` | The pack's root config file. A relative path inside the pack directory. |
| `include` | list of globs | — | Extra files to bundle, relative to the pack directory. `**` is supported. |
| `mockly_min_version` | string | — | The oldest Mockly that may load the pack, e.g. `1.4.0`. Recorded in the manifest; an older Mockly refuses the pack (`requires mockly 1.4.0 or newer`). Development builds don't enforce it. |

The pack's **name and version are not in `pack.yaml`**. They come from the
reference you build with (`-t`), like a Docker image tag.

`include` is an **allow-list**, not an ignore-list: only the entrypoint and
the files matched by `include` are packed, so stray local files never leak
into a published pack. Every glob must match at least one file — a typo is a
build error (`pack: include glob "missing/**" matched no files`). A symbolic
link is followed only if it stays inside the pack directory.

A bundled file's name must mean the same file on Linux, macOS and Windows:

- each path segment uses only the ASCII letters and digits and `.` `_` `-`
  `+` `=` `,` `@` (no spaces, no `~`, no other characters);
- no segment is `..`, ends in a dot, or is a Windows device name (`CON`,
  `NUL`, `COM1`, … with or without an extension);
- a path is at most 255 bytes and 32 segments deep, a segment at most 128
  bytes;
- `manifest.json`, `info.json` and `CHECKSUMS.sha256` at the pack root, in any
  letter case, are reserved for the pack's own metadata.

`pack.yaml` is read strictly. An unknown key is an error, and so is a file
with more than one YAML document (a `---` separator):

```
Error: pack: parsing pack.yaml: line 3: unknown key "foo" (the keys of pack.yaml are: description, license, tags, owner, entrypoint, mockly_min_version, include)
```

## Build with `mockly pack`

```sh
mockly pack ./payments-api -t localhost:5000/payments-team/payments-api:1.0.0 --dry-run
```

```
Pack localhost:5000/payments-team/payments-api:1.0.0 (dry run) — 2 file(s), 354 bytes:
  fixtures/payment.json
  mockly.yaml
```

`--dry-run` runs the whole build and all its checks, prints the files that
would be bundled and their total size, and keeps no tarball. Without it:

```sh
mockly pack ./payments-api -t localhost:5000/payments-team/payments-api:1.0.0
```

```
Built localhost:5000/payments-team/payments-api:1.0.0
  tarball: /home/dev/.cache/mockly/builds/localhost:5000/payments-team/payments-api/1.0.0/pack.tar.gz
  digest:  sha256:73080a2a70fd1fb49c2efc2d9a7f7a66fa8cfd41e7f84969cd74bb31f63902c0
  size:    726 bytes
```

| Flag | Description |
|---|---|
| `-t, --tag <ref>` | **Required.** The reference to build as: `[host/]namespace/name:tag`. A host-less reference gets the [default registry](using-packs.md#the-default-registry) host. |
| `-o, --output <file>` | Write the tarball here instead of the local build store. |
| `--dry-run` | Run the build and its checks, list the files and total size; keep no tarball. |

Building is local: no network, no upload. By default the tarball goes to the
**build store** inside the [cache](using-packs.md#the-cache), keyed by its
reference (`<cache>/builds/<host>/<namespace>/<name>/<tag>/pack.tar.gz`), where
`mockly publish <ref>` finds it. `mockly cache clean` empties the build store
too.

The tag must be one exact version — what gets published, and a published
version can never be replaced. A range or a missing tag is refused:

```
Error: pack: a pack is built as one exact version, but "localhost:5000/payments-team/payments-api:^1.0.0" has the version range "^1.0.0"; give it a full version, e.g. localhost:5000/payments-team/payments-api:1.0.0
```

**The build loads the pack the way a consumer will.** The tarball is put
through exactly what a consumer's `mockly start` does with it — from the
bundled files alone, without your environment variables or the rest of your
directory, validated like any config and against the
[rules for packs](#what-may-be-in-a-pack). A pack that would not load for the
people who install it does not build:

```
Error: pack: this pack would fail to load for consumers: pack payments-team/payments-api:1.0.0: parsing config "/tmp/mockly-pack-build-3499479217/stage/mockly.yaml": mock "get-payment": body.file "./fixtures/payment.json": stat /tmp/mockly-pack-build-3499479217/stage/fixtures/payment.json: no such file or directory
(a pack is loaded from its bundled files alone: every file the config references must be the entrypoint or listed under include: in pack.yaml, and "${VAR}" is only filled from the config's own vars: map or a "${VAR:-default}" — never from the environment)
```

Settings a consumer's Mockly will drop are reported as warnings
(`warn: pack …: ignoring http.record (a pack can't enable record mode)`).

### What is in the tarball

| Entry | Content |
|---|---|
| `manifest.json` | Name (`namespace/name`), tag, entrypoint, `mockly_min_version` and the **footprint**: every port the pack binds per protocol, with its HTTP/WebSocket/GraphQL paths and gRPC methods, and an FTP server's passive port range as `passive_ports: {from, to}`. Consumers read this before downloading the pack, for the [port conflict check](using-packs.md#conflicts). |
| `info.json` | `pack.yaml`'s description, license, owner and tags, plus a summary line per mock. |
| your files | The entrypoint and the `include` matches, at their original relative paths. |
| `CHECKSUMS.sha256` | sha256 of each of your files. |

### Reproducible builds

Building the same files with the same reference always produces a
**byte-identical tarball**, and so the same digest: entries are written in a
fixed order with a fixed timestamp (the Unix epoch), mode `0644` and no owner.
That is what makes re-publishing idempotent — CI can re-run a publish job
safely.

The reference is part of the manifest, so the same files built as `1.0.0` and
`1.0.1` have different digests.

A consumer checks the footprint against the config the pack really contains,
on what the port pre-check goes by: the ports per protocol, the GraphQL
endpoint path of each, and the passive port ranges. A manifest that declares
less than the config binds is refused (the pack was not built by
`mockly pack`, or altered afterwards); one that declares more is accepted
with a warning. The listed paths and methods are descriptive, so a pack does
not depend on the Mockly version that built it.

### Size limits

| Limit | Value | Checked by |
|---|---|---|
| `manifest.json` | 256 KiB | `mockly pack`, the registry, every client |
| `info.json` | 2 MiB | `mockly pack`, the registry, every client |
| `pack.tar.gz` (compressed) | 64 MiB | `mockly pack`, `mockly publish`, the registry, every client |
| Unpacked size (sum of all entries) | 256 MiB | `mockly pack`, `mockly publish`, the registry, every client |
| Number of entries | 10,000 | `mockly pack`, `mockly publish`, the registry, every client |
| A pack's `index.json` (its version list) | 4 MiB, 10,000 versions | the registry, every client |

A manifest that is too large means the footprint lists too many paths or
methods; split the pack. Besides their size, the three documents are read
strictly — a repeated key, or one that differs from a known field only in
letter case, is an error — and with bounds on what they hold (for example at
most 10,000 mock summaries in `info.json`).

An oversized pack does not build:

```
Error: pack: the tarball is 70008437 bytes, over the limit of 67108864 bytes (64 MiB) for a pack; registries and clients refuse anything larger, so bundle less under include: in pack.yaml
```

## What may be in a pack

A pack is third-party content to whoever consumes it, so a consumer's Mockly
loads it in a sandbox, and `mockly pack` refuses to build a pack that breaks
one of these rules:

- **No environment variables.** `${NAME}` in a pack never reads the consumer's
  environment — a pack cannot copy a secret from someone's shell into, say, a
  webhook body. Only the pack's own `vars:` map and `${NAME:-default}`
  fallbacks are used; anything else is an error:

    ```
    Error: pack: this pack would fail to load for consumers: pack payments-team/payments-api:1.0.1: expanding env vars in config "…/mockly.yaml": undefined variable(s) referenced with no default: HOME (use "${VAR:-default}", or add it to the config's "vars:" map)
    ```

- **Includes stay inside the pack.** The entrypoint's own `include:` patterns
  must be relative and may not climb out of the pack directory.
- **Every referenced file must be bundled.** Body files (`body: {file: …}` /
  `{dir: …}`) are relative to the config file that names them and stay in its
  directory. `openapi` / `asyncapi` / `proto` specs and TLS `cert_file` /
  `key_file` are relative to the **entrypoint's directory** — as they are for
  the same config run with `mockly start -c` — and may use `..` to reach
  another file of the pack, but not leave it. Absolute paths and paths through
  a symbolic link are rejected, and every file must be the entrypoint or
  listed under `pack.yaml`'s `include`.
- **No dependencies.** A pack cannot declare `packs:` of its own.
- **Nothing that writes to the consumer's disk.** HTTP record mode and a NATS
  JetStream `store_dir` are dropped. An enabled one is reported with a
  warning; an `http.record` block is dropped even when it is disabled:

    ```
    warn: pack localhost:5055/acme-test/tr:1.0.0: ignoring http.record (a pack can't enable record mode)
    ```

- **It must be valid on its own.** The pack has to pass the same validation as
  any config, and its HTTP mocks may only name listeners the pack itself
  declares.
- **Every key and value is one Mockly reads.** `mockly pack` refuses a config
  with a key no setting reads (a misspelling, or a setting at the wrong level)
  or a value a server does not implement (a DNS record `type: AAA`, say) —
  warnings anywhere else, but a published version can't be fixed. A consumer
  whose Mockly differs from the one that built the pack gets warnings for
  what it does not know, and the pack still loads.
- **Every entry has an id.** Mocks, rules, files, mailboxes, traps — in every
  protocol — and scenarios each need an `id`, unique within its protocol (or
  among the scenarios). Ids are how consumers override an entry and how
  everything kept per mock is keyed.
- **WebSocket paths are simple:** plain segments and `{name}` parameters,
  optionally ending in `/*`.
- **gRPC mocks name their method.**
- **The `mockly:` block is ignored.** UI and management API ports belong to
  the consumer.

```
Error: pack: this pack would fail to load for consumers: pack acme-test/b1:1.0.1 breaks the rules for packs (every entry of a pack needs an id that is unique in its protocol, WebSocket paths must be simple, gRPC mocks need a method):
  - protocols.http.mocks[1] has no id
```

What the pack does beyond answering requests is up to the consumer, who has to
[allow](using-packs.md#capabilities-allow) it on the pack's `packs:` entry:
its **webhooks** and **SNMP traps** are removed unless allowed (and then reach
public addresses only), and so are protocol-wide **faults** in its scenarios.
A pack's scenario may only patch the pack's own mocks.

Also keep in mind how the pack will be [merged](using-packs.md#how-packs-merge-into-mockly-start):
give every mock a stable, descriptive `id`, and prefer a distinctive port or
path prefix over `8080` and `/`. For a protocol other than HTTP, WebSocket,
gRPC, GraphQL and CoAP, the pack's server cannot share a port with anyone
else's, so pick a port consumers are unlikely to use.

### Test a pack before you publish it

`mockly pack` (and `mockly publish`) already load the pack exactly as a
consumer will, so a pack that would not load does not build. What they cannot
check is how it merges into somebody's project. For that, publish to a
throwaway registry on localhost and consume it:

```sh
export SCRATCH_TOKEN=scratch
mockly registry serve --listen 127.0.0.1:5000 --storage "$(mktemp -d)" --token-env SCRATCH_TOKEN &
MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000=scratch \
  mockly publish ./payments-api -t localhost:5000/payments-team/payments-api:0.0.1

mkdir /tmp/try && cd /tmp/try
printf 'packs:\n  - ref: localhost:5000/payments-team/payments-api:0.0.1\n' > mockly.yaml
mockly start
```

A published version can never be replaced, so a broken one costs you a
version number.

## Versioning and immutability

- Versions are **exact [semver](https://semver.org)**: `1.4.2`,
  `2.0.0-rc.1`. Not `1.4`, not `v1.4.2`, not `latest`, no leading zeros
  (`01.4.2`) and no build metadata (`1.4.2+build.5`): a version has one
  spelling. Each number has at most 9 digits.
- A published version is **immutable**. Publishing the same bytes again is a
  no-op; publishing different bytes under an existing version is refused.
  There is no overwrite — fix forward with a new version, and
  [yank](#yanking-deprecating-and-removing) the broken one.
- Two tags may not differ only in letter case.
- A pack can have at most 10,000 versions, the most an `index.json` may
  list; publishing the 10,001st is refused with `400`. A registry may set a
  lower cap (`max_versions_per_pack`).
- Consumers pick versions with ranges (`^1.4.0`, `~1.4.0`), so follow semver:
  a change that breaks consumers — a removed mock, a renamed id, a moved port
  or path — is a major version.
- Pre-releases (`2.0.0-rc.1`) are only chosen by `latest` or a range when no
  stable version matches, so they are safe to publish alongside stable
  versions.
- Consumers pin the digest of what they downloaded in their `mockly.lock`. If
  a registry ever serves different bytes for a version,
  [every consumer's next resolve fails](using-packs.md#a-changed-digest-is-a-hard-error).

## Yanking, deprecating and removing

Three ways to tell consumers a version or a pack should no longer be used,
from the gentlest. The first two take a token that may publish to the pack's
namespace; every change is recorded in the registry's log as an `audit` line.

**Yank a version** — it stays downloadable, but ranges and `latest` stop
resolving to it, so nobody picks it up anew:

```sh
mockly yank acme.internal/payments-team/payments-api:2.3.0 --reason "wrong refund status codes; use 2.3.1"
mockly yank acme.internal/payments-team/payments-api:2.3.0 --undo
```

Projects that pinned it exactly, or have it in `mockly.lock`, keep working and
see a warning with the reason whenever they resolve it (see
[Yanked and deprecated packs](using-packs.md#yanked-and-deprecated-packs));
`mockly update` moves them off it. Clients older than yank support ignore the
mark and still resolve to it.

**Deprecate a pack** — every version keeps resolving as before, and every
resolve warns with your message:

```sh
mockly deprecate acme.internal/payments-team/payments-api --message "use payments-team/payments-v2"
mockly deprecate acme.internal/payments-team/payments-api --undo
```

**Remove a version** — for content that must not be served at all (a leaked
secret, a licence problem). It needs a registry **admin** token
([`admin: true`](../registry/configuration.md#tokens)) and a reason, and can't
be undone:

```sh
mockly registry remove acme.internal/payments-team/payments-api:2.3.0 --reason "contained a production API key"
```

The version's files are deleted; its index entry stays as a tombstone
(`removed` and `yanked`), so the tag can never be published again and its
files answer `410` with the reason. Every install that needs it fails with
that reason — a copy already in someone's local cache keeps working for them.

On a [mirror](../registry/mirror.md), yank and remove upstream packs on the
upstream: the mirror refuses them (`409`) and follows the upstream within
`index_ttl`.

## Publish with `mockly publish`

Three forms:

```sh
# 1. A reference: uploads the tarball `mockly pack -t <ref>` left in the build store
mockly pack ./payments-api -t localhost:5000/payments-team/payments-api:1.0.0
mockly publish localhost:5000/payments-team/payments-api:1.0.0

# 2. A tarball: uploads that exact file (e.g. one built with `mockly pack -o`)
mockly publish ./pack.tar.gz -t localhost:5000/payments-team/payments-api:1.0.0

# 3. A source directory: builds it (to a temporary file), then uploads
mockly publish ./payments-api -t localhost:5000/payments-team/payments-api:1.0.1
```

```
Published localhost:5000/payments-team/payments-api:1.0.0
  digest: sha256:73080a2a70fd1fb49c2efc2d9a7f7a66fa8cfd41e7f84969cd74bb31f63902c0
  size:   726 bytes

Use it from mockly.yaml:

packs:
  - ref: localhost:5000/payments-team/payments-api:1.0.0
```

`-t, --tag <ref>` is required with a tarball or a directory and not allowed
with a reference. An argument that reads as a pack reference
(`namespace/name[:tag]`, with or without a host) is taken as one, whatever is
on disk; anything else is a file or directory path. To publish a path that
reads like a reference, write it as a path: `./payments/api`, not
`payments/api`. If both exist, `-t` makes it an error that says so.

Invocation mistakes — a missing or misplaced `-t`, a tag that is not an exact
version — print the error followed by the command's usage:

```
Error: publishing ./payments-api needs -t <host/namespace/name:version>

Usage:
  mockly publish <ref | tarball | source-dir> [flags]
…
```

The registry is the host in the reference. The upload is a single `PUT`.

### What is validated locally

Before anything is sent:

- the reference pins an exact version and has no `#fragment`;
- the tarball is at most 64 MiB;
- it is a well-formed pack: gzip'd tar of regular files only, with
  [portable names](#packyaml), `manifest.json` / `info.json` /
  `CHECKSUMS.sha256` present and within their limits, every file's checksum
  matching, entrypoint present, within the unpacked-size and entry limits;
- it was **built for this reference** — the name and tag in its manifest match:

    ```
    Error: /tmp/pack-rc.tar.gz is not a valid pack to publish as localhost:5055/payments-team/payments-api:1.3.0: invalid pack: tarball was built as payments-team/payments-api:1.2.0-rc.1, not payments-team/payments-api:1.3.0 (rebuild with `mockly pack -t localhost:5055/payments-team/payments-api:1.3.0`)
    ```

- it **loads the way a consumer's Mockly will load it**, the same check
  `mockly pack` makes — so a tarball you did not just build can't burn a
  version either.

The registry repeats the archive checks on what it receives.

### Outcomes

`mockly publish` exits **0** when the version is on the registry afterwards —
newly created, or already there with identical bytes — and **1** for
everything else. A failure prints `Error: <message>`; only an invocation
mistake adds the usage text.

| Registry answer | Meaning | What `mockly publish` prints | Exit |
|---|---|---|---|
| 201 | Version created. | `Published <ref>` | 0 |
| 200 | Identical bytes were already published. | `<ref> was already published with identical content — nothing to do` | 0 |
| 401 | No token, or a token the registry does not know. | ``…: 401 publishing requires a token — <host> requires authentication; run `mockly auth login <host>` or set MOCKLY_REGISTRY_TOKEN_<HOST>`` | 1 |
| 403 | The token is valid but may not publish to this namespace. | `…: 403 token "ci" may not publish to namespace "other-team" — your <host> token isn't allowed to do this` | 1 |
| 409 | The version exists with different content — or, on a [mirror](../registry/mirror.md), the name belongs to the upstream. | `<host> refused <ref>: payments-team/payments-api:1.0.0 is already published with different content; versions are immutable` | 1 |
| 400 | The registry found the pack invalid, or the pack has as many versions as it may have. | `…: <host> refused the request (400): <reason>` | 1 |
| 408 | The upload stalled, was too slow, or took longer than the registry allows. | `…: <host> refused the request (408): upload cut off: <reason>` | 1 |
| 413 | Over 64 MiB. Normally caught locally first. | `…: <host> refused the request (413): pack is over the 67108864-byte limit` | 1 |
| 429 | Every upload slot is taken. Retried first. | `…: 429 <reason> — <host> is busy; try again in a moment` | 1 |
| 503 | The registry is shutting down, its storage is read-only, or a mirror could not reach its upstream to check the name. | `…: 503 <reason> — <host> can't take this right now` | 1 |
| 507 | The registry is out of space, or the pack would go over one of its quotas. | `…: 507 <reason> — <host> can't store this (out of space or over a quota); its operator has to make room` | 1 |

The upload is sent with `Expect: 100-continue`. Everything the registry can
decide without the tarball is answered before it leaves your machine: 401,
403, 413 (from the declared size), 429, 503 (shutting down, read-only
storage, a mirror's unreachable upstream), 507 (low space, a quota), the 400
for a pack that has as many versions as it may have, and on a mirror the 409
for a name that belongs to the upstream. A 409 for different content, a 400
for an invalid pack and a 408 come only once the upload is in, and so can a
503 (the registry started shutting down) or a 507 (the volume filled up)
during it. A 429, or a 503 that
comes with `Retry-After` (the registry is shutting down), is retried — up to six attempts in all, waiting as long as
the registry asks. On a 401, a credential helper is asked once more for a
fresh token before giving up. An upload is never redirected: a registry that
answers with a redirect is an error naming where it pointed. The upload has
no overall time limit; one that makes no progress for 60 seconds, or averages
under 16 KiB/s over two minutes, is aborted.

## `mockly auth`

Public registries need no setup. A registry that restricts publishing (or
reading) needs a credential, stored **per host on your machine** — never in
`mockly.yaml` or `mockly.lock`.

### `mockly auth login <host>`

Give exactly one of three flags:

```sh
# Token on stdin: stays out of shell history and the process list
echo "$TOKEN" | mockly auth login mockly-registry.acme.internal --token-stdin

# Token as an argument (prefer --token-stdin)
mockly auth login mockly-registry.acme.internal --token "$TOKEN"

# A program that prints a fresh token whenever one is needed
mockly auth login mockly-registry.acme.internal --credential-helper /usr/local/bin/acme-token
```

```
Logged in to localhost:5000 as ci
  may publish to: payments-team
```

- `<host>` is `host[:port]` exactly as it appears in references — no
  `https://`. Hosts are matched case-insensitively.
- The credential is **checked against the registry before it is stored**
  (`GET /v1/auth/whoami`); a rejected token is not saved:

    ```
    Error: not logged in: token rejected by localhost:5055 (missing or unknown token)
    ```

  For a registry without that endpoint (a static file host), the token is
  stored unchecked, with a note.
- Logging in again replaces the host's stored credential.
- There is no interactive or browser login. Giving none, or more than one,
  of the three flags is an invocation mistake and prints the usage:

    ```
    Error: give exactly one of --token-stdin, --token or --credential-helper (interactive and browser login aren't supported yet)

    Usage:
      mockly auth login <host> [flags]
    …
    ```

- If the host's `MOCKLY_REGISTRY_TOKEN_<HOST>` variable is set, login says so
  (`Note: … is set and takes precedence over this session.`).

**`--credential-helper`** follows the Docker credential-helper protocol, so
existing `docker-credential-*` programs work: the helper is run as
`<helper> get` with the host on stdin, and prints either
`{"Secret": "<token>"}` or the bare token. A bare name is looked up on `PATH`;
the absolute path is what gets stored. The helper runs once per command (not
per request), is given 30 seconds, and is asked once more if the registry
answers 401.

### `mockly auth status`

Lists every host Mockly has a credential for — a stored session, a
`MOCKLY_REGISTRY_TOKEN_<HOST>` variable in the environment, or both — and
checks each against its registry:

```
localhost:5055
  token, stored 2026-12-25
  ✓ stored token is valid, as ci
```

Where both exist the variable is the credential Mockly uses, so it is the one
checked:

```
localhost:5055
  token, stored 2026-12-25
  overridden by MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055 — that is the credential mockly uses and the one checked here
  ✓ MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055 is valid, as ci
```

A variable alone is listed as `token from the environment (<NAME>)` and
checked the same way. A `MOCKLY_REGISTRY_TOKEN_*` variable that is not the
variable of any valid host is reported as ignored, with the naming rule — or,
for the usual slip of writing the port's `:` as one `_`, with the variable
that was meant:

```
MOCKLY_REGISTRY_TOKEN_LOCALHOST_5055 is set but does not name a registry host, so mockly ignores it; the variable for host localhost:5055 is MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055
```

(`localhost.5055` is not taken for a host: no hostname ends in an all-digit
label, so a registry host is refused if it does, unless it is an IPv4
address.)

| Exit | Meaning |
|---|---|
| 0 | Every credential was accepted (or `--offline`). |
| 1 | At least one was rejected (the registry answered 401). |
| 2 | None was rejected, but at least one could not be checked (the registry could not be reached, or a credential helper failed). |

A registry without a `/v1/auth/whoami` endpoint (for example a static file
server) can't check a token. It is listed as
`can't be checked (registry has no whoami endpoint)` and does not change the
exit status.

`--offline` only lists, without contacting any registry. With nothing stored
and no variable set it prints `Not logged in to any registry.`

### `mockly auth logout <host>`

Removes the stored credential (`Logged out of <host>`); exits 1 with
`not logged in to <host>` if there was none. It does not revoke the token at
the registry, and it says so if the host's environment variable is still set
(`Note: … is still set and will keep being used.`).

### Where sessions are stored

| | |
|---|---|
| File | `~/.mockly/sessions.json`, or the path in `MOCKLY_SESSIONS_FILE` |
| Permissions | file `0600`, its directory created `0700` — owner only |
| Content | per host: the token in plain text, **or** the absolute path of the credential helper; and when it was stored |

The file holds bearer tokens in plain text. Use a credential helper to keep
tokens out of it.

A session file that cannot be parsed never breaks reads from a public
registry: it is ignored with a warning, and `mockly auth status` reports it.
The next `mockly auth login` or `logout` copies it aside
(`sessions.json.corrupt-<time>`, owner-only) and replaces it. A file written
by a newer Mockly is left alone.

### Precedence

For each registry host, the first of these that is set is used:

1. `MOCKLY_REGISTRY_TOKEN_<HOST>` — see
   [the naming rule](using-packs.md#tokens-mockly_registry_token_host);
2. the stored session for that host (its token, or its helper's output);
3. nothing: the request is anonymous.

The environment variable wins even when it is wrong: a stale variable makes a
valid stored session unusable until it is unset. `mockly auth login` and
`mockly auth logout` say so when the variable is set.

A token is only ever sent to the host it belongs to. On a redirect to another
host, port or scheme the `Authorization` header is dropped, and a redirect
from HTTPS to HTTP is refused.

### Without a home directory

In a container with no `HOME` (and no `MOCKLY_SESSIONS_FILE`):

- reading from public registries works — "no place to keep a session" is
  treated as "no session";
- `MOCKLY_REGISTRY_TOKEN_<HOST>` works, for reads and for `mockly publish`;
- `mockly auth login`, `logout` and `status` fail with
  `pack: locating home dir: $HOME is not defined`. Set `MOCKLY_SESSIONS_FILE`
  to use them.

The cache needs a location too: set `MOCKLY_CACHE_DIR`
(see [The cache](using-packs.md#the-cache)).
