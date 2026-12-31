# Mockly.Testcontainers

> **SPIKE — see [dever-labs/mockly#371](https://github.com/dever-labs/mockly/issues/371).**
> This package validates feasibility only. It is **not published to Hex**,
> has **no CI workflow**, and is **not wired into this repo's release
> pipeline (release-please)**. See [Spike status](#spike-status) below
> before depending on it for anything beyond local experimentation.

Run Mockly in Docker-backed Elixir tests on top of upstream
[`testcontainers-elixir`](https://hex.pm/packages/testcontainers).

The package starts `ghcr.io/dever-labs/mockly:latest`, waits for the
management API to become ready, and provides a thin HTTP client for mocks,
scenarios, fault injection, and logs/calls.

## Requirements

- Elixir ~> 1.14 / Erlang-OTP with `:inets` and `:ssl` (both part of a
  standard OTP install)
- Docker

## Quickstart

```elixir
{:ok, _pid} = Testcontainers.start_link()

config = Mockly.Testcontainers.Container.new()
{:ok, container} = Testcontainers.start_container(config)
base_url = Mockly.Testcontainers.Container.api_base_url(container)

Mockly.Testcontainers.Client.add_mock(base_url, %{
  "id" => "get-user",
  "request" => %{"method" => "GET", "path" => "/users/1"},
  "response" => %{"status" => 200, "body" => ~s({"id":1})}
})

http_base_url = Mockly.Testcontainers.Container.http_base_url(container)
{:ok, {{_, 200, _}, _headers, body}} =
  :httpc.request(:get, {String.to_charlist("#{http_base_url}/users/1"), []}, [], [])

Testcontainers.stop_container(container.container_id)
```

## Design

Unlike `clients/rust-testcontainers` (which depends on a separate driver
crate), this follows the same self-contained pattern as
`clients/python-testcontainers`: one package, no separate Elixir "driver"
dependency.

- **`Mockly.Testcontainers.Container`** — a config struct + `Testcontainers.ContainerBuilder`
  implementation (the same pattern upstream's `RedisContainer`/`MinioContainer`
  use): `new/0`, `with_image/2`, `with_check_image/2`, `with_inline_config/2`,
  `with_wait_timeout/2`, `with_reuse/2`, and host/port/URL accessors.
- **`Mockly.Testcontainers.Client`** — functions for mocks, state, scenarios,
  fault injection, and logs/calls, built on Erlang's built-in `:httpc` and
  [`Jason`](https://hex.pm/packages/jason) rather than a third-party HTTP
  client library, to keep the dependency footprint small. Every function
  takes the management API's **base URL string** (not the
  `%Testcontainers.Container{}` struct) as its first argument — this
  decouples the client from `Testcontainers`' live registry/GenServer, so it
  can be unit-tested against a plain HTTP stub without Docker.
- Request/response bodies are plain maps mirroring Mockly's JSON wire format
  (see `docs/openapi.yaml` in the main repo), not dedicated structs — this
  keeps the spike's surface area small compared to the typed models in
  `clients/python-testcontainers/src/mockly_testcontainers/_types.py`.

## API

### `Mockly.Testcontainers.Container`

| Function | Description |
|---|---|
| `new/0` | Config struct with Mockly's default image, ports, and inline config. |
| `with_image/2` | Override the Mockly image. |
| `with_check_image/2` | Override the regex used to validate the image before starting. |
| `with_inline_config/2` | Replace the inline `mockly.yaml` written into the container. |
| `with_wait_timeout/2` | Override the readiness-wait timeout (ms). |
| `with_reuse/2` | Reuse an already-running container (testcontainers "reuse" mode). |
| `with_packs/2` | Append mock packs (references as in a `packs:` entry's `ref`, or entries with `:port_offset`, `:path_prefix` and `:allow`) to the config as a top-level `packs:` block (default or inline config). Building raises when the inline config has a `packs:` block of its own. |
| `with_pack/3` | Append one mock pack with its remaps and capabilities: `with_pack(config, ref, port_offset: 100, path_prefix: "/hooks", allow: ["webhooks"])`. Raises `ArgumentError` for an entry mockly would refuse (mockly's own rules). |
| `pack_id/1`, `pack_id/2` | `{:ok, "host/namespace/name"}` for a reference, the id the client's `pack:` option takes. A host-less ref resolves against `mockly-packs.dever.dk` (the container does not see your `MOCKLY_DEFAULT_REGISTRY_HOST`; pass the host as the second argument if you set it in the container). `Mockly.Testcontainers.Pack.pack_id!/1` raises instead. |
| `with_lock_file/2` | Copy the project's `mockly.lock` to `/config/mockly.lock`, next to the config. Building raises when the file can't be read. |
| `with_frozen_lockfile/1`, `with_offline/1`, `with_deny_yanked/1` | Pass `--frozen-lockfile` / `--offline` / `--deny-yanked` to `mockly start`. |
| `with_registry_token/3` | Set `MOCKLY_REGISTRY_TOKEN_<HOST>` in the container's environment (raises `ArgumentError` for an invalid host; `inspect/1` of the struct leaves the environment out). |
| `with_cache_dir/2` | Bind-mount a host directory as the pack cache (`MOCKLY_CACHE_DIR`); the container's UID 65532 must be able to write to it for downloads and `--frozen-lockfile`. |
| `with_exposed_port/2` | Expose a port a pack's own server listens on — the pack's port plus its `:port_offset` (`Testcontainers.get_port(container, port)`). |
| `http_port/1`, `api_port/1` | Host-mapped ports for the started container. |
| `http_base_url/1`, `api_base_url/1` | Base URLs for the mocked protocol / management API. |

A pack's mocks are served on the ports the pack declares, plus its `:port_offset`:

```elixir
config =
  Mockly.Testcontainers.Container.new()
  |> Mockly.Testcontainers.Container.with_packs(["registry.example.com/acme/payments:^1.0.0"])
  |> Mockly.Testcontainers.Container.with_lock_file("test/mockly.lock")
  |> Mockly.Testcontainers.Container.with_frozen_lockfile()
  |> Mockly.Testcontainers.Container.with_registry_token("registry.example.com", System.fetch_env!("REGISTRY_TOKEN"))
  |> Mockly.Testcontainers.Container.with_exposed_port(8080)
```

A pack with a port of its own that may fire its webhooks:

```elixir
ref = "registry.example.com/acme/hooks:^1.0.0"

config =
  Mockly.Testcontainers.Container.new()
  |> Mockly.Testcontainers.Container.with_pack(ref, port_offset: 100, allow: ["webhooks"])
  |> Mockly.Testcontainers.Container.with_exposed_port(8180) # the pack's 8080 + 100

{:ok, container} = Testcontainers.start_container(config)
{:ok, pack} = Mockly.Testcontainers.Container.pack_id(ref) # "registry.example.com/acme/hooks"
{:ok, calls} = Mockly.Testcontainers.Client.get_calls(Mockly.Testcontainers.Container.api_base_url(container), "hook", pack: pack)
```

### `Mockly.Testcontainers.Client`

Mocks: `add_mock/2`, `list_mocks/1`, `update_mock/3`, `patch_mock/3`, `delete_mock/2`
State: `get_state/2`, `set_state/3`, `delete_state/3`, `reset/1`
Scenarios: `list_scenarios/1`, `create_scenario/2`, `get_scenario/3`, `update_scenario/3`, `delete_scenario/2`, `activate_scenario/3`, `deactivate_scenario/3`, `list_active_scenarios/1`
Faults: `set_fault/2`, `clear_fault/1`
Logs & calls: `get_logs/3`, `get_logs_count/3`, `clear_logs/1`, `get_calls/3`, `clear_calls/3`, `clear_all_calls/1`, `wait_for_calls/3`

Ids are percent-encoded as one path segment (as JavaScript's `encodeURIComponent` does), so an id holding `/`, `?` or `%` is sent intact.

`get_calls`, `clear_calls`, `wait_for_calls`, `get_logs`, `get_logs_count`, `get_scenario`, `activate_scenario`, `deactivate_scenario`, `get_state`, `set_state` and `delete_state` take an optional `pack: "host/namespace/name"` keyword: a [mock pack](https://github.com/dever-labs/mockly/blob/main/docs/packs/using-packs.md), sent as `?pack=`, to address that pack's mock or scenario — or, for the state functions, that pack's own state namespace. Left out (or `nil`), the local config's:

```elixir
:ok = Client.activate_scenario(api, "payments-down", pack: "registry.example.com/acme/payments")
{:ok, _} = Client.set_state(api, %{"balance" => "0"}, pack: "registry.example.com/acme/payments")
```

## Testing this package

```sh
mix test                    # unit tests only (no Docker required)
mix test --include integration   # adds the Docker-backed integration test
```

Unit tests run `Client` against a small `:gen_tcp`-based HTTP stub
(`test/support/fake_api.ex`), mirroring `FakeHttpServer` in
`clients/php-testcontainers/tests`. The integration test starts a real
Mockly container via `Testcontainers.start_container/1`.

## Spike status

This package was built to answer: *is a Mockly testcontainers module for
Elixir feasible, and what would it look like?* It is deliberately scoped
down from full client parity:

**Done:**
- `Container` + `Client` modules, compiling and passing unit + integration
  tests against `ghcr.io/dever-labs/mockly:latest`.

**Explicitly deferred pending a decision to pursue full parity:**
- Publishing to [Hex](https://hex.pm) (`mix hex.publish`).
- A CI workflow of its own running this package's unit tests. (Its
  integration tests run in `ci.yml`'s `test-testcontainers` job, against an
  image built from the checkout, with the other testcontainers modules'.)
- A "driver" (non-Docker) Elixir package — see the issue for the open
  question of whether a standalone driver is wanted in addition to this
  testcontainers module. (The docs site has a page for this module:
  `docs/clients/elixir.md`.)
- Wiring the version into release-please.

See [dever-labs/mockly#371](https://github.com/dever-labs/mockly/issues/371)
for the full discussion and recommendation.
