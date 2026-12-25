# CLI Reference

```
mockly start       [--config <file>] [--ui-port <n>] [--api-port <n>] [--watch] [--frozen-lockfile]
mockly apply       --config <file>
mockly config      validate [file]
mockly generate    <spec-file> [-o <file>] [--http-port <n>]
mockly list
mockly add http    --method GET --path /foo --status 200 --body '{"ok":true}'
mockly add page    --path /checkout --file ./page.html | --dir ./site/docs
mockly delete      <mock-id>
mockly status
mockly reset
mockly preset      list | show <name> | use <name>
mockly scenario    list | active | activate <id> | deactivate <id>
mockly fault       set [--status <n>] [--delay <d>] [--delay-min <d>] [--delay-max <d>] [--body <s>] [--error-rate <f>] [--rate-limit <n>] [--rate-limit-status <n>] | clear | status
mockly new         <dir> [--from-preset <name>]
mockly pack        <source-dir> -t <ref> [-o <file>] [--dry-run]
mockly publish     <ref> | <file.tar.gz> -t <ref> | <source-dir> -t <ref>
mockly fetch       [<ref> ...] [--save]
mockly update      [<ref> ...]
mockly cache       clean
mockly auth        login <host> (--token-stdin | --token <t> | --credential-helper <path>) | logout <host> | status [--offline]
mockly registry    serve [--config <file>] [--listen <addr>] [--storage <dir>] [--private] [--token-env <VAR>] [--upstream <url>] [--log-format text|json] [--log-level <lvl>] | token
```

> The `fault` CLI subcommand only controls the **HTTP** protocol's direct
> fault (`/api/fault/http`). To inject faults on other protocols (DNS, gRPC,
> Redis, Kafka, etc.), use the [Management API](management-api.md#fault-injection) directly
> (`POST/GET/DELETE /api/fault/{protocol}`) or bundle them into a
> [scenario](../testing/scenarios.md).

---

## Global flag

| Flag | Default | Description |
|---|---|---|
| `-c, --config <path>` | `mockly.yaml` | Config file path, or a directory containing a `mockly.yaml` plus additional `*.yaml` mock files. Accepted by every command except `mockly registry serve`, which has its own `--config`. |

On failure every command prints `Error: <message>` and its usage text to
stderr and exits with status 1.

---

## `mockly start`

Start all configured mock servers. If the config declares
[`packs:`](../packs/using-packs.md), they are resolved, downloaded, verified
and merged in first.

| Flag | Description |
|---|---|
| `--ui-port <n>` | Override the UI port. |
| `--api-port <n>` | Override the management API port. |
| `--watch` | Watch the config file (and any included files) for changes and reload mocks in place, without restarting. See [Hot-reload](../getting-started/configuration.md#hot-reload-with-watch). |
| `--frozen-lockfile` | Strict mode for CI: fail if `mockly.lock` is missing or out of sync with `packs:`, never resolve versions or write the lock, and re-verify cached packs. Packs missing from the cache are still downloaded. See [`--frozen-lockfile`](../packs/using-packs.md#-frozen-lockfile). |

---

## Mock pack commands

See [Mock Packs](../packs/index.md) for the concepts. A `<ref>` is a pack
reference, `[host[:port]/]namespace/name[:tag]`
([syntax](../packs/using-packs.md#reference-syntax)).

### `mockly new <dir>`

Scaffold a pack source directory: a `pack.yaml` and an entrypoint
`mockly.yaml`. [More](../packs/authoring-packs.md#scaffold-a-pack-with-mockly-new).

| Flag | Description |
|---|---|
| `--from-preset <name>` | Seed the entrypoint and metadata from a bundled preset (see `mockly preset list`). |

```sh
mockly new ./payments-api
mockly new ./keycloak-pack --from-preset keycloak
```

### `mockly pack <source-dir>`

Build a pack tarball from a source directory. Build only: no network, no
upload. [More](../packs/authoring-packs.md#build-with-mockly-pack).

| Flag | Description |
|---|---|
| `-t, --tag <ref>` | **Required.** Pack reference to tag the build: `[host/]namespace/name:tag`. |
| `-o, --output <file>` | Write the tarball to this path instead of the local build store. |
| `--dry-run` | Print the resolved file list and total size without writing a tarball. |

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

The reference must pin an exact version. Exits 0 when the version was created
or already existed with identical content; 1 otherwise.

### `mockly fetch [<ref> ...]`

Download packs into the local cache and record them in `mockly.lock`, without
starting any servers. With no arguments: every pack declared in `packs:`.
[More](../packs/using-packs.md#mockly-fetch).

| Flag | Description |
|---|---|
| `--save` | Also add the fetched refs to `mockly.yaml`'s `packs:` list. Needs at least one `<ref>`. |

```sh
mockly fetch
mockly fetch payments-team/payments-api:^2.3.0
mockly fetch acme.internal/payments-team/payments-api:2.3.0 --save
```

### `mockly update [<ref> ...]`

Re-resolve declared packs to the newest version matching each tag or range,
and rewrite their `mockly.lock` entries. With arguments, only those packs
(they must be declared in `packs:`). No flags.
[More](../packs/using-packs.md#mockly-update).

```sh
mockly update
mockly update payments-team/payments-api
```

### `mockly cache clean`

Remove all downloaded packs and locally built pack tarballs. `clean` is the
only `mockly cache` subcommand. [More](../packs/using-packs.md#the-cache).

### `mockly auth`

Manage credentials for restricted pack registries, stored per host on this
machine. [More](../packs/authoring-packs.md#mockly-auth).

| Command | Description |
|---|---|
| `mockly auth login <host>` | Store a credential for a registry host, after checking it against the registry. |
| `mockly auth logout <host>` | Remove the stored credential for a registry host. |
| `mockly auth status` | List registry hosts with stored credentials and check them. Exits non-zero if a check fails. |

| Flag | Command | Description |
|---|---|---|
| `--token-stdin` | `login` | Read the token from stdin. |
| `--token <token>` | `login` | Token to store (prefer `--token-stdin`). |
| `--credential-helper <path>` | `login` | Program that prints a token for the host (a path, or a name on `PATH`). |
| `--offline` | `status` | Only list stored credentials; don't contact the registries. |

`login` takes exactly one of its three flags.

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

### Client (`start`, `fetch`, `update`, `pack`, `publish`, `auth`, `cache`)

| Variable | Default | Description |
|---|---|---|
| `MOCKLY_REGISTRY_TOKEN_<HOST>` | — | Bearer token for one registry host. `<HOST>` is the host upper-cased with every non-alphanumeric character replaced by `_`: `mockly-packs.dever.dk` → `MOCKLY_REGISTRY_TOKEN_MOCKLY_PACKS_DEVER_DK`. Takes precedence over a stored session. Refused if one set variable would stand for two of the hosts in use. [Details](../packs/using-packs.md#tokens-mockly_registry_token_host). |
| `MOCKLY_DEFAULT_REGISTRY_HOST` | `mockly-packs.dever.dk` | Registry host (`host[:port]`) used for references written without a host. |
| `MOCKLY_CACHE_DIR` | `mockly` under the user cache directory (`~/.cache/mockly` on Linux) | Where downloaded packs (`packs/`) and locally built tarballs (`builds/`) are kept. |
| `MOCKLY_SESSIONS_FILE` | `~/.mockly/sessions.json` | Where `mockly auth` stores registry credentials. |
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
