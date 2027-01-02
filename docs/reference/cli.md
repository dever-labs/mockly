# CLI Reference

```
mockly start       [--config <file>] [--api-port <n>] [--watch] [--frozen-lockfile] [--offline] [--deny-yanked]
mockly apply       --config <file>
mockly config      validate [file] [--frozen-lockfile] [--strict]
mockly generate    <spec-file> [-o <file>] [--http-port <n>]
mockly list
mockly add http    --method GET --path /foo --status 200 --body '{"ok":true}' [--delay <d>] [--id <id>]
mockly add page    --path /checkout --file ./page.html | --dir ./site/docs [--id <id>]
mockly delete      <mock-id> [--protocol <protocol>]
mockly status
mockly reset
mockly preset      list | show <name> | use <name> [--http-port <n>] [--api-port <n>]
mockly scenario    list | active | activate <id> [--pack <pack>] | deactivate <id> [--pack <pack>]
mockly fault       set [--status <n>] [--delay <d>] [--delay-min <d>] [--delay-max <d>] [--body <s>] [--error-rate <f>] [--rate-limit <n>] [--rate-limit-status <n>] | clear | status
mockly new         <dir> [--from-preset <name>] [--force]
mockly pack        <source-dir> -t <ref> [-o <file>] [--dry-run]
mockly publish     <ref> | <file.tar.gz> -t <ref> | <source-dir> -t <ref>
mockly yank        <ref>:<tag> [--reason <why>] [--undo]
mockly deprecate   <ref> (--message <text> | --undo)
mockly fetch       [<ref> ...] [--save] [--offline]
mockly update      [<ref> ...]
mockly cache       list [--json] | verify [--remove] | clean [<ref> ...]
mockly search      [<query> ...] [--registry <host>] [--limit <n>] [--offset <n>] [--json]
mockly info        <[host/]namespace/name[:tag]> [--json]
mockly auth        login <host> (--token-stdin | --token <t> | --credential-helper <path>) | logout <host> | status [--offline]
mockly registry    serve [--config <file>] [--listen <addr>] [--storage <dir>] [--private] [--token-env <VAR>] [--upstream <url>] [--log-format text|json] [--log-level <lvl>] [--metrics-listen <addr>] | token | remove <ref>:<tag> --reason <why>
```

> `mockly fault set` only sets the **HTTP** protocol's direct fault
> (`POST /api/fault/http`). `mockly fault clear` clears the direct faults of
> **every** protocol (`DELETE /api/fault`), and `mockly fault status` shows
> them all (`GET /api/fault`). To set a fault on another protocol (DNS, gRPC,
> Redis, Kafka, etc.), use the [Management API](management-api.md#fault-injection) directly
> (`POST/GET/DELETE /api/fault/{protocol}`) or bundle it into a
> [scenario](../testing/scenarios.md).

---

## Global flag

| Flag | Default | Description |
|---|---|---|
| `-c, --config <path>` | `mockly.yaml` | Config file path, or a directory containing a `mockly.yaml` plus additional `*.yaml` mock files. Accepted by every command except `mockly registry serve`, which has its own `--config`. |

`mockly --version` (or `-v`, on `mockly` itself, not on a command) prints the
version, as `mockly version v<major>.<minor>.<patch>`, and exits. A build
from a checkout between releases prints its Go pseudo-version, one without
version information `(devel)`.

On failure a command prints `Error: <message>` once to stderr and exits with
status 1 (`mockly auth status` uses 1 and 2, see below). The usage text follows
only when the command was invoked wrongly: an unknown flag, a wrong number of
arguments, or a mistake the command finds in its arguments, such as
`mockly auth login` without exactly one of its token flags or a
`mockly publish` tarball or directory without `-t`. An unknown command is
followed by a pointer at `mockly --help`.

---

## `mockly start`

Start all configured mock servers. If the config declares
[`packs:`](../packs/using-packs.md), they are resolved, downloaded, verified
and merged in first.

| Flag | Description |
|---|---|
| `--api-port <n>` | Override the management API port. The web UI is served on this port too. |
| `--ui-port <n>` | **Deprecated, ignored.** The web UI is served on the management API port; use `--api-port`. Accepted with a warning. |
| `--watch` | Watch the config file (and any included files) for changes and reload mocks in place, without restarting. See [Hot-reload](../getting-started/configuration.md#hot-reload-with-watch). A reload takes packs from `mockly.lock` and the local cache only, as `--offline` does: it never downloads, and `--deny-yanked` is checked at start, not on reloads. |
| `--deny-yanked` | Fail instead of warning when a pack version in use (pinned exactly or in `mockly.lock`) is [yanked](../packs/using-packs.md#yanked-and-deprecated-packs). Costs one `index.json` request per pack, also when everything is cached, so it can't be combined with `--offline`. |
| `--frozen-lockfile` | Strict mode for CI: fail if `mockly.lock` is missing, empty or out of sync with `packs:`, never resolve versions or write the lock, and verify every pack against the digests pinned in `mockly.lock`, cached packs included. Packs missing from the cache are still downloaded (unless `--offline`). See [`--frozen-lockfile`](../packs/using-packs.md#-frozen-lockfile). |
| `--offline` | Never use the network: take every declared pack from `mockly.lock` and the local cache, and fail, naming the pack, if one is not pinned or not cached. `mockly.lock` is not written. With `--frozen-lockfile`, a run guaranteed not to touch the network. See [`--offline`](../packs/using-packs.md#-offline). |

---

## Runtime commands

`list`, `add http`, `add page`, `delete`, `status`, `reset`, `apply`,
`fault` and `scenario` talk to the management API of a running Mockly. They
read the config (`-c`, or `-f` for `apply`) only for where that API is:
`localhost` on `mockly.api.port`, over `https` when `mockly.api.tls.enabled`
is set. A config that does not load is an error.

Any answer from the API other than `2xx` is an error: the command prints
`Error: API error <status>: <message>` and exits 1 (`mockly delete` of a mock
that does not exist, for one). `scenario activate` and `deactivate` name the
scenario in their error instead. `apply` sends every mock even after one
fails, prints an `error:` line for each failure, and then exits 1.

**API over TLS.** The API's certificate is verified against the system's
trusted roots plus the certificate in `mockly.api.tls.cert_file`, when that
file exists, so a self-signed certificate that Mockly wrote there (see
[TLS](../getting-started/configuration.md#tls)) is trusted as it is. A
relative `cert_file` is read from the working directory, as Mockly itself
reads it. A certificate that is kept only in memory (no `cert_file`) can't be
verified: the command fails and says so; pass `--insecure` to skip the check.

| Flag | Description |
|---|---|
| `--insecure` | When `mockly.api.tls` is enabled, don't verify the API's certificate. |

### `mockly delete <id>`

| Flag | Default | Description |
|---|---|---|
| `--protocol <protocol>` | `http` | The protocol whose mock to delete: any protocol of [`/api/mocks/{protocol}`](management-api.md), e.g. `websocket`, `grpc`, `redis`. |

---

## `mockly config validate [file]`

Load and validate a config without starting anything. It never touches the
network and never writes `mockly.lock`, with or without `--frozen-lockfile`:
declared packs are taken from `mockly.lock` and the local cache only, so a
pack that is not pinned or not cached fails validation, which says to run
`mockly fetch` first.

| Flag | Description |
|---|---|
| `--frozen-lockfile` | Validate the packs as `mockly start --frozen-lockfile` would use them: fail if `mockly.lock` is missing, empty or out of sync with `packs:`, and verify every cached pack against the digests pinned in `mockly.lock`. Never downloads anything. |
| `--strict` | Fail when your config files have keys Mockly does not read (misspelt, or at the wrong level). Without it they are printed as warnings, with file and line. |

## `mockly scenario activate|deactivate <id>`

| Flag | Description |
|---|---|
| `--pack <host/namespace/name>` | The pack the scenario comes from (the `source` that `mockly scenario list` shows). Without it, the scenario of your own config is meant. |

---

## Mock pack commands

See [Mock Packs](../packs/index.md) for the concepts. A `<ref>` is a pack
reference, `[host[:port]/]namespace/name[:tag]`
([syntax](../packs/using-packs.md#reference-syntax)).

### `mockly new <dir>`

Scaffold a pack source directory: a `pack.yaml` and an entrypoint
`mockly.yaml`. In a directory that already has a `mockly.yaml` and no
`pack.yaml`, only `pack.yaml` is written and the config is left as it is.
Nothing is overwritten without `--force`.
[More](../packs/authoring-packs.md#scaffold-a-pack-with-mockly-new).

| Flag | Description |
|---|---|
| `--from-preset <name>` | Seed the entrypoint and metadata from a bundled preset (see `mockly preset list`). |
| `--force` | Replace an existing `pack.yaml` / `mockly.yaml` in `<dir>` with a fresh scaffold. |

```sh
mockly new ./payments-api
mockly new ./keycloak-pack --from-preset keycloak
mockly new .                 # in a directory with a mockly.yaml: add pack.yaml
```

### `mockly pack <source-dir>`

Build a pack tarball from a source directory. Build only: no network, no
upload. [More](../packs/authoring-packs.md#build-with-mockly-pack).

| Flag | Description |
|---|---|
| `-t, --tag <ref>` | **Required.** Pack reference to tag the build: `[host/]namespace/name:tag`, with one exact version as the tag. |
| `-o, --output <file>` | Write the tarball to this path instead of the local build store. |
| `--dry-run` | Run the whole build and its checks and print the file list and total size, but keep no tarball. |

The build fails if the pack would not load for the people who install it: it
is loaded from the bundled files alone, as a consumer's Mockly loads it.

```sh
mockly pack ./payments-api -t acme.internal/payments-team/payments-api:2.3.0
mockly pack ./payments-api -t payments-team/payments-api:2.3.0 --dry-run
mockly pack ./payments-api -t payments-team/payments-api:2.3.0 -o /tmp/pack.tar.gz
```

### `mockly publish <ref | tarball | source-dir>`

Upload a pack to the registry named by its reference.
[More](../packs/authoring-packs.md#publish-with-mockly-publish).

| Form | Uploads |
|---|---|
| `mockly publish <ref>` | The tarball `mockly pack -t <ref>` put in the local build store. |
| `mockly publish <file.tar.gz> -t <ref>` | That exact tarball. |
| `mockly publish <source-dir> -t <ref>` | The directory, built first. |

| Flag | Description |
|---|---|
| `-t, --tag <ref>` | Reference to publish as. Required when publishing a tarball path or source directory. |

The reference must pin an exact version (`2.3.0`, `2.3.0-rc.1`; no build
metadata such as `+build.5`, no leading zeros). Exits 0 when the version was
created or already existed with identical content; 1 otherwise. A registry
that answers 429, or 503 with `Retry-After`, is retried, up to six attempts in
all. A 503 without `Retry-After` (read-only storage, an unreachable upstream)
is not retried.

### `mockly yank <ref>:<tag>` and `mockly deprecate <ref>`

Mark a version yanked (ranges and `latest` skip it; exact pins and lockfiles
still get it, with a warning) or a whole pack deprecated (every resolve
warns). They need a token that may publish to the namespace.
[More](../packs/authoring-packs.md#yanking-deprecating-and-removing).

| Flag | Description |
|---|---|
| `--reason <why>` | (`yank`) Shown to everyone who still uses the version. One line, at most 200 bytes. |
| `--message <text>` | (`deprecate`) What to use instead. One line, at most 1024 bytes. |
| `--undo` | Take the yank or the deprecation off. |

### `mockly fetch [<ref> ...]`

Download packs into the local cache without starting any servers. With no
arguments: every pack declared in `packs:`, pinned in `mockly.lock`; entries
of packs no longer declared are dropped from the lock. With refs: just those
packs, cached only (`mockly.lock` is not changed) unless `--save` adds them to
the project. [More](../packs/using-packs.md#mockly-fetch).

| Flag | Description |
|---|---|
| `--save` | Also add the fetched refs to `mockly.yaml`'s `packs:` list. Needs at least one `<ref>`. |
| `--offline` | Download nothing: check that every pack is pinned in `mockly.lock` and cached, naming the first that is not. `mockly.lock` is not written. Not with `--save`. |

```sh
mockly fetch
mockly fetch payments-team/payments-api:^2.3.0
mockly fetch acme.internal/payments-team/payments-api:2.3.0 --save
```

### `mockly update [<ref> ...]`

Re-resolve declared packs to the newest version matching each tag or range,
and rewrite their `mockly.lock` entries, dropping entries of packs no longer
declared. With arguments, only those packs are re-resolved (they must be
declared in `packs:`). No flags.
[More](../packs/using-packs.md#mockly-update).

```sh
mockly update
mockly update payments-team/payments-api
```

### `mockly cache`

[More](../packs/using-packs.md#the-cache).

| Subcommand | Description |
|---|---|
| `list [--json]` | List the downloaded packs: name, version, tarball digest and size on disk. |
| `verify [--remove]` | Re-hash every cached tarball and check the extracted files against it. Corrupt entries are reported (exit non-zero), or removed with `--remove`. |
| `clean` | Remove all downloaded packs, locally built pack tarballs and the cache's lock files. |
| `clean <ref> ...` | Remove only the cached versions (and build-store tarballs) of those packs that each ref's tag matches: every version without a tag, one for an exact tag, the versions in a `^`/`~` range. |

### `mockly search [<query> ...]`

Search a registry's packs (its `GET /v1/search`): every word must appear in a
pack's name, description, owner, tags or protocols; no words lists every pack.
[More](../packs/using-packs.md#find-packs-mockly-search-and-mockly-info).

| Flag | Description |
|---|---|
| `--registry <host>` | Registry to search. Default: the default registry (`MOCKLY_DEFAULT_REGISTRY_HOST`). |
| `--limit <n>` | Results per page (default 50; the registry caps it at 200). |
| `--offset <n>` | Results to skip. |
| `--json` | Print `{"registry", "results", "total"}` as JSON. |

### `mockly info <ref>`

Show a pack's published versions (publish time, tarball digest), its latest
version, which version the reference's tag or range resolves to, and the
description, license, owner, tags and mocks of that version. Exits non-zero
if no version matches. `--json` prints the same as JSON.

```sh
mockly info payments-team/payments-api
mockly info acme.internal/payments-team/payments-api:^2.0.0 --json
```

### `mockly auth`

Manage credentials for restricted pack registries, stored per host on this
machine. [More](../packs/authoring-packs.md#mockly-auth).

| Command | Description |
|---|---|
| `mockly auth login <host>` | Store a credential for a registry host, after checking it against the registry. |
| `mockly auth logout <host>` | Remove the stored credential for a registry host. |
| `mockly auth status` | List every registry host mockly has a credential for — a stored session, a `MOCKLY_REGISTRY_TOKEN_<HOST>` variable, or both (the variable wins and is the one checked) — and check each against its registry. Exits 0 when all were accepted (or with `--offline`), 1 when at least one was rejected (401), 2 when none was rejected but at least one could not be checked. A registry without a whoami endpoint (a static file server) is listed as `can't be checked (registry has no whoami endpoint)` and does not change the exit status. |

| Flag | Command | Description |
|---|---|---|
| `--token-stdin` | `login` | Read the token from stdin. |
| `--token <token>` | `login` | Token to store (prefer `--token-stdin`). |
| `--credential-helper <path>` | `login` | Program that prints a token for the host (a path, or a name on `PATH`). |
| `--offline` | `status` | Only list stored credentials; don't contact the registries. |

`login` takes exactly one of its three flags; otherwise it prints its usage.

```sh
echo "$TOKEN" | mockly auth login registry.acme.internal --token-stdin
mockly auth login registry.acme.internal --credential-helper /usr/local/bin/acme-token
```

### `mockly registry`

Run a self-hosted pack registry. [More](../registry/index.md).

| Command | Description |
|---|---|
| `mockly registry serve` | Serve a pack registry. |
| `mockly registry token` | Generate a new registry token and its sha256 for `registry.yaml`. |
| `mockly registry remove <ref>:<tag> --reason <why>` | Delete a version's files for good, leaving a tombstone (the tag can't be published again; its files answer `410`). Needs an [admin](../registry/index.md#admin-tokens) token. |

Flags of `mockly registry serve`:

| Flag | Default | Description |
|---|---|---|
| `--config <file>` | — | Path to a [`registry.yaml`](../registry/configuration.md). |
| `--listen <addr>` | `:5000` | Address to listen on. |
| `--storage <dir>` | `./mockly-registry` | Directory to store packs in (relative to the working directory). |
| `--private` | `false` | Require a token for reads and search too. |
| `--token-env <VAR>` | — | Also accept the token in this env var for publishing to every namespace (the token is named after the variable). |
| `--upstream <url>` | — | Mirror this upstream registry; overrides `upstream.url` only. |
| `--log-format <fmt>` | `text` | Log format: `text` or `json`. |
| `--log-level <lvl>` | `info` | Log level: `debug`, `info`, `warn` or `error`. |
| `--metrics-listen <addr>` | — | Where to serve `/metrics`: `main` (on `--listen`) or an address of its own such as `:9090`, which also serves `/healthz` and `/readyz`. Not served by default. |

```sh
mockly registry serve --storage ./registry --token-env REGISTRY_TOKEN
mockly registry serve --config /etc/mockly/registry.yaml --log-format json
```

`mockly search`, `mockly info` and `mockly show` do not exist yet; see
[Not yet available](../packs/index.md#not-yet-available).

---

## Environment variables

Variables read by the pack and registry commands. (`${VAR}` substitution
inside config files is described in
[Variables and environment substitution](../getting-started/configuration.md#variables-and-environment-substitution).)

### Client (`start`, `fetch`, `update`, `search`, `info`, `pack`, `publish`, `auth`, `cache`)

| Variable | Default | Description |
|---|---|---|
| `MOCKLY_REGISTRY_TOKEN_<HOST>` | — | Bearer token for one registry host. `<HOST>` is the host upper-cased, with `.` written as `_`, `-` as `__` and the `:` before a port as `___`: `mockly-packs.dever.dk` → `MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK`, `localhost:5000` → `MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000`. Two hosts never share a variable. Takes precedence over a stored session. `mockly auth status` prints the exact name, and names a set variable that matches no host. [Details](../packs/using-packs.md#tokens-mockly_registry_token_host). |
| `MOCKLY_DEFAULT_REGISTRY_HOST` | `mockly-packs.dever.dk` | Registry host (`host[:port]`) used for references written without a host. |
| `MOCKLY_CACHE_DIR` | `mockly` under the user cache directory (`~/.cache/mockly` on Linux) | Where downloaded packs (`packs/`) and locally built tarballs (`builds/`) are kept. |
| `MOCKLY_SESSIONS_FILE` | `~/.mockly/sessions.json` | Where `mockly auth` stores registry credentials. |
| `MOCKLY_REGISTRY_MIN_RATE` | `16384` | The slowest a pack download or upload may run, in bytes per second, averaged over two minutes, before it is aborted. `0` turns the rule off, for a link that really is that slow. Anything that is not a non-negative integer is ignored with a warning. Independently, a transfer that moves no byte for 60 seconds is aborted. |
| `HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY` | — | Honoured for all registry requests. |

### Registry server (`registry serve`)

`mockly registry serve` has no fixed environment variables of its own. It
reads the variables that its configuration **names**:

| Named by | Holds |
|---|---|
| `tokens[].env` in `registry.yaml` | An accepted token, in plain text. |
| `--token-env <VAR>` | A token accepted for publishing to every namespace. |
| `upstream.token_env` in `registry.yaml` | The token a mirror presents to its upstream. |

Each must be set and non-empty when the server starts. A mirror's requests to
its upstream honour `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`.
