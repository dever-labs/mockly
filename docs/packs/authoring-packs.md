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

> `mockly new` refuses to run when the directory already contains a
> `pack.yaml`, but it does **not** check for an existing `mockly.yaml` and will
> overwrite one. Scaffold into a new directory, then copy your config in.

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
| `mockly_min_version` | string | — | Recorded in the manifest. **Not enforced** by any Mockly version yet. |

The pack's **name and version are not in `pack.yaml`**. They come from the
reference you build with (`-t`), like a Docker image tag.

`include` is an **allow-list**, not an ignore-list: only the entrypoint and
the files matched by `include` are packed, so stray local files never leak
into a published pack. Every glob must match at least one file — a typo is a
build error (`pack: include glob "missing/**" matched no files`) — and no
bundled file name may contain `..`.

Unknown keys in `pack.yaml` are ignored without a warning, so check the
spelling of field names.

## Build with `mockly pack`

```sh
mockly pack ./payments-api -t localhost:5000/payments-team/payments-api:1.0.0 --dry-run
```

```
Pack localhost:5000/payments-team/payments-api:1.0.0 (dry run) — 2 file(s), 354 bytes:
  fixtures/payment.json
  mockly.yaml
```

`--dry-run` prints the files that would be bundled and their total size, and
writes nothing. Without it:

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
| `--dry-run` | List the files and total size; write nothing. |

Building is local: no network, no upload. By default the tarball goes to the
**build store** inside the [cache](using-packs.md#the-cache), keyed by its
reference (`<cache>/builds/<host>/<namespace>/<name>/<tag>/pack.tar.gz`), where
`mockly publish <ref>` finds it. `mockly cache clean` empties the build store
too.

Use an exact version as the tag. `mockly pack` accepts a reference with a range
or no tag at all, but the result can never be published.

### What is in the tarball

| Entry | Content |
|---|---|
| `manifest.json` | Name, tag, entrypoint and the **footprint**: every port the pack binds per protocol, with its HTTP/WebSocket/GraphQL paths and gRPC methods. Consumers read this before downloading the pack, for the [port conflict check](using-packs.md#conflicts). |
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

### Size limits

| Limit | Value | Checked by |
|---|---|---|
| `manifest.json` | 256 KiB | `mockly pack`, the registry |
| `info.json` | 4 MiB | `mockly pack`, the registry |
| `pack.tar.gz` (compressed) | 64 MiB | `mockly publish`, the registry, every client |
| Unpacked size (sum of all entries) | 256 MiB | `mockly publish`, the registry, every client |
| Number of entries | 10,000 | `mockly publish`, the registry, every client |
| A pack's `index.json` (its version list) | 4 MiB | the registry, every client |

A manifest that is too large means the footprint lists too many paths or
methods; split the pack.

`mockly pack` does not check the tarball size itself — an oversized pack
builds, and is rejected by `mockly publish` before anything is uploaded:

```
Error: /tmp/big.tar.gz is 70008437 bytes, over the 67108864-byte pack limit
```

## What may be in a pack

A pack is third-party content to whoever consumes it, so a consumer's Mockly
loads it in a sandbox. Write the pack to these rules:

- **No environment variables.** `${NAME}` in a pack never reads the consumer's
  environment — a pack cannot copy a secret from someone's shell into, say, a
  webhook body. Only the pack's own `vars:` map and `${NAME:-default}`
  fallbacks are used; anything else is an error for the consumer:

    ```
    Error: pack localhost:5055/payments-team/evil:1.0.0: expanding env vars in config "…/mockly.yaml": undefined variable(s) referenced with no default: HOME (use "${VAR:-default}", or add it to the config's "vars:" map)
    ```

- **Includes stay inside the pack.** The entrypoint's own `include:` patterns
  must be relative and may not climb out of the pack directory.
- **Every referenced file must be bundled, by relative path.** Body files
  (`body: {file: …}` / `{dir: …}`), `openapi` / `asyncapi` / `proto` specs and
  TLS `cert_file` / `key_file` must be relative paths to files listed in
  `pack.yaml`'s `include`. Absolute paths and `..` are rejected.
- **No dependencies.** A pack cannot declare `packs:` of its own.
- **Nothing that writes to the consumer's disk.** HTTP record mode and a NATS
  JetStream `store_dir` are dropped with a warning:

    ```
    warn: pack localhost:5055/acme-test/tr:1.0.0: ignoring http.record (a pack can't enable record mode)
    ```

- **It must be valid on its own.** The pack has to pass the same validation as
  any config, and its HTTP mocks may only name listeners the pack itself
  declares.
- **The `mockly:` block is ignored.** UI and management API ports belong to
  the consumer.

Also keep in mind how the pack will be [merged](using-packs.md#how-packs-merge-into-mockly-start):
give every mock a stable, descriptive `id` (ids are how consumers override a
mock, and how they collide with other packs), and prefer a distinctive port or
path prefix over `8080` and `/`.

### Test a pack before you publish it

> **`mockly pack` does not load the pack the way a consumer does.** It parses
> the entrypoint on *your* machine — with your environment variables and your
> whole working directory — so a pack can build and publish cleanly and still
> fail for everyone who uses it. In particular none of these fail the build:
>
> - a body file or config `include:` that is not listed in `pack.yaml`'s
>   `include`;
> - a `${VAR}` that happens to be set in your shell;
> - a config that fails validation (a duplicate mock id, an undeclared
>   listener).
>
> A published version can never be replaced, so a broken one costs you a
> version number.

Two checks catch these before the real publish:

```sh
# 1. Config errors
mockly config validate ./payments-api/mockly.yaml

# 2. The real thing: publish to a throwaway registry on localhost and consume it
export SCRATCH_TOKEN=scratch
mockly registry serve --listen 127.0.0.1:5000 --storage "$(mktemp -d)" --token-env SCRATCH_TOKEN &
MOCKLY_REGISTRY_TOKEN_LOCALHOST_5000=scratch \
  mockly publish ./payments-api -t localhost:5000/payments-team/payments-api:0.0.1

mkdir /tmp/try && cd /tmp/try
printf 'packs:\n  - ref: localhost:5000/payments-team/payments-api:0.0.1\n' > mockly.yaml
mockly start        # fails here, with the pack's name, if the pack is broken
```

What a consumer sees for a pack with an unbundled body file:

```
Error: pack localhost:5055/payments-team/payments-api:2.0.0-broken.1: parsing config "…/mockly.yaml": mock "get-payment": body.file "./fixtures/payment.json": stat …/fixtures/payment.json: no such file or directory
```

## Versioning and immutability

- Versions are **exact [semver](https://semver.org)**: `1.4.2`,
  `2.0.0-rc.1`. Not `1.4`, not `v1.4.2`, not `latest`.
- A published version is **immutable**. Publishing the same bytes again is a
  no-op; publishing different bytes under an existing version is refused.
  There is no unpublish, yank or overwrite — fix forward with a new version.
- Two tags may not differ only in letter case.
- Consumers pick versions with ranges (`^1.4.0`, `~1.4.0`), so follow semver:
  a change that breaks consumers — a removed mock, a renamed id, a moved port
  or path — is a major version.
- Pre-releases (`2.0.0-rc.1`) are only chosen by `latest` or a range when no
  stable version matches, so they are safe to publish alongside stable
  versions.
- Consumers pin the digest of what they downloaded in their `mockly.lock`. If
  a registry ever serves different bytes for a version,
  [every consumer's next resolve fails](using-packs.md#a-changed-digest-is-a-hard-error).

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
with a reference. An argument that exists on disk is treated as a file or
directory; one that does not exist is treated as a path if it starts with `.`
or `/` or ends in `.tar.gz` / `.tgz`, and as a reference otherwise.

The registry is the host in the reference. The upload is a single `PUT`.

### What is validated locally

Before anything is sent:

- the reference pins an exact version and has no `#fragment`;
- the tarball is at most 64 MiB;
- it is a well-formed pack: gzip'd tar of regular files only, safe relative
  paths, `manifest.json` / `info.json` / `CHECKSUMS.sha256` present, every
  file's checksum matching, entrypoint present, within the unpacked-size and
  entry limits;
- it was **built for this reference** — the name and tag in its manifest match:

    ```
    Error: /tmp/pack-rc.tar.gz was built as payments-team/payments-api:1.2.0-rc.1, not payments-team/payments-api:1.3.0 (rebuild with `mockly pack -t localhost:5055/payments-team/payments-api:1.3.0`)
    ```

- no [token variable stands for two hosts](using-packs.md#tokens-mockly_registry_token_host).

The registry repeats the same checks on what it receives.

### Outcomes

`mockly publish` exits **0** when the version is on the registry afterwards —
newly created, or already there with identical bytes — and **1** for
everything else. Like every `mockly` command, a failure prints
`Error: <message>` followed by the command's usage text.

| Registry answer | Meaning | What `mockly publish` prints | Exit |
|---|---|---|---|
| 201 | Version created. | `Published <ref>` | 0 |
| 200 | Identical bytes were already published. | `<ref> was already published with identical content — nothing to do` | 0 |
| 401 | No token, or a token the registry does not know. | ``…: 401 publishing requires a token — <host> requires authentication; run `mockly auth login <host>` or set MOCKLY_REGISTRY_TOKEN_<HOST>`` | 1 |
| 403 | The token is valid but may not publish to this namespace. | `…: 403 token "ci" may not publish to namespace "other-team" — your <host> token isn't allowed to do this` | 1 |
| 409 | The version exists with different content — or, on a [mirror](../registry/mirror.md), the name belongs to the upstream. | `<host> refused <ref>: payments-team/payments-api:1.0.0 is already published with different content; versions are immutable` | 1 |
| 413 | Over 64 MiB. Normally caught locally first. | `…: unexpected status 413: pack is over the 67108864-byte limit` | 1 |
| 400 | The registry found the pack invalid. | `…: unexpected status 400: <reason>` | 1 |
| 503 | A mirror could not reach its upstream to check the name. Try again. | `…: unexpected status 503: can't confirm that <name> is not a pack of the upstream registry, which is unavailable; try again later` | 1 |

The upload is sent with `Expect: 100-continue`, so a 401, 403, 409 or 413 is
answered before the tarball leaves your machine. On a 401, a credential helper
is asked once more for a fresh token before giving up. The upload has no
overall time limit; one that makes no progress for 60 seconds is aborted.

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
- There is no interactive or browser login.

**`--credential-helper`** follows the Docker credential-helper protocol, so
existing `docker-credential-*` programs work: the helper is run as
`<helper> get` with the host on stdin, and prints either
`{"Secret": "<token>"}` or the bare token. A bare name is looked up on `PATH`;
the absolute path is what gets stored. The helper runs once per command (not
per request), is given 30 seconds, and is asked once more if the registry
answers 401.

### `mockly auth status`

Lists the hosts with a stored credential and checks each one against its
registry:

```
localhost:5055
  token, stored 2026-12-25
  ✓ stored token is valid, as ci
```

It exits non-zero if any checked credential is rejected or cannot be checked.
`--offline` only lists, without contacting any registry. With nothing stored
it prints `Not logged in to any registry.`

`MOCKLY_REGISTRY_TOKEN_*` variables that are set are listed as
`env: <NAME> is set`. A variable is only *checked* when its host also has a
stored session — in which case it, not the session, is the credential that is
checked:

```
localhost:5055
  token, stored 2026-12-25
  overridden by MOCKLY_REGISTRY_TOKEN_LOCALHOST_5055 — that is the credential mockly uses and the one checked here
  ✓ MOCKLY_REGISTRY_TOKEN_LOCALHOST_5055 is valid, as ci
env: MOCKLY_REGISTRY_TOKEN_LOCALHOST_5055 is set
```

### `mockly auth logout <host>`

Removes the stored credential (`Logged out of <host>`); exits 1 with
`not logged in to <host>` if there was none. It does not revoke the token at
the registry, and it warns if an environment variable for the host is still
set.

### Where sessions are stored

| | |
|---|---|
| File | `~/.mockly/sessions.json`, or the path in `MOCKLY_SESSIONS_FILE` |
| Permissions | file `0600`, its directory created `0700` — owner only |
| Content | per host: the token in plain text, **or** the absolute path of the credential helper; and when it was stored |

The file holds bearer tokens in plain text. Use a credential helper to keep
tokens out of it.

A session file that cannot be parsed never breaks reads from a public
registry: it is ignored with a warning, `mockly auth status` reports it, and
the next `mockly auth login` replaces it.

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
