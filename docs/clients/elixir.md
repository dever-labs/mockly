# Mockly — Elixir Testcontainers

The Elixir module runs Mockly in Docker for ExUnit tests, on top of
[`testcontainers-elixir`](https://hex.pm/packages/testcontainers). There is no
Elixir driver (a package that runs the `mockly` binary on the host): use this
module.

!!! warning "Spike"
    This package is a feasibility spike
    ([dever-labs/mockly#371](https://github.com/dever-labs/mockly/issues/371)).
    It is **not published to Hex** and not part of the release pipeline, so
    depend on it from Git and pin a commit.

## Requirements

- Elixir ~> 1.14 and Erlang/OTP with `:inets` and `:ssl` (both in a standard
  OTP install)
- Docker

## Install

```elixir
# mix.exs
defp deps do
  [
    {:mockly_testcontainers,
     git: "https://github.com/dever-labs/mockly.git",
     sparse: "clients/elixir-testcontainers",
     only: :test}
  ]
end
```

## Quickstart

```elixir
alias Mockly.Testcontainers.{Client, Container}

{:ok, _pid} = Testcontainers.start_link()

{:ok, container} = Testcontainers.start_container(Container.new())
api = Container.api_base_url(container)

{:ok, _} =
  Client.add_mock(api, %{
    "id" => "get-user",
    "request" => %{"method" => "GET", "path" => "/users/1"},
    "response" => %{"status" => 200, "body" => ~s({"id":1})}
  })

http = Container.http_base_url(container)
{:ok, {{_, 200, _}, _headers, _body}} =
  :httpc.request(:get, {String.to_charlist("#{http}/users/1"), []}, [], [])

Testcontainers.stop_container(container.container_id)
```

The container runs `ghcr.io/dever-labs/mockly:latest` and the module waits for
the management API before `start_container/1` returns.

## Design

- **`Mockly.Testcontainers.Container`** is a config struct and a
  `Testcontainers.ContainerBuilder` implementation, the pattern upstream's
  `RedisContainer` and `MinioContainer` use.
- **`Mockly.Testcontainers.Client`** holds the management API functions, built
  on Erlang's `:httpc` and [`Jason`](https://hex.pm/packages/jason). Each one
  takes the management API's **base URL string** (not the container struct)
  as its first argument, so it can be unit-tested against a plain HTTP stub.
- Request and response bodies are plain maps in Mockly's JSON wire format
  (see the [management API reference](../reference/management-api.md)), not dedicated structs.

## Container options

| Function | Description |
|---|---|
| `new/0` | Config struct with Mockly's default image, ports and config. |
| `with_image/2` | Override the Mockly image. |
| `with_check_image/2` | Override the regex the image is validated against before starting. |
| `with_inline_config/2` | Replace the `mockly.yaml` written into the container. |
| `with_wait_timeout/2` | Override the readiness wait (ms, default 60000). |
| `with_reuse/2` | Reuse a running container (testcontainers' reuse mode). |
| `http_port/1`, `api_port/1` | Host-mapped ports of the started container. |
| `http_base_url/1`, `api_base_url/1` | Base URLs of the mocked HTTP server and the management API. |

## Starting with mock packs

The pack options are the [ones every client has](index.md#starting-with-mock-packs),
as `Container` functions:

| Function | Description |
|---|---|
| `with_packs/2` | Append mock packs (references as in a `packs:` entry's `ref`, or entries with `:port_offset`, `:path_prefix` and `:allow`) to the config as a top-level `packs:` block (default or inline config). Building the container raises when the inline config has a `packs:` block of its own: list every pack in one place. |
| `with_pack/3` | Append one mock pack with its remaps and capabilities: `with_pack(config, ref, port_offset: 100, path_prefix: "/hooks", allow: ["webhooks"])`. Raises `ArgumentError` for an entry mockly would refuse (mockly's own rules). |
| `pack_id/1`, `pack_id/2` | `{:ok, "host/namespace/name"}` for a reference, the id the client's `pack:` option takes. A host-less ref resolves against `mockly-packs.dever.dk` (the container does not see your `MOCKLY_DEFAULT_REGISTRY_HOST`; pass the host as the second argument if you set it in the container). `Mockly.Testcontainers.Pack.pack_id!/1` raises instead. |
| `with_lock_file/2` | Copy the project's `mockly.lock` to `/config/mockly.lock`, next to the config. Building the container raises when the file can't be read (e.g. it does not exist). |
| `with_frozen_lockfile/1`, `with_offline/1`, `with_deny_yanked/1` | Pass `--frozen-lockfile` / `--offline` / `--deny-yanked` to `mockly start`. Offline with deny-yanked raises `ArgumentError` when the container is built. |
| `with_registry_token/3` | Set `MOCKLY_REGISTRY_TOKEN_<HOST>` in the container's environment (raises `ArgumentError`, naming the host only, for an invalid host; `inspect/1` of the struct leaves the environment out). `Mockly.Testcontainers.RegistryTokens.env_var_name/1` gives the name. |
| `with_cache_dir/2` | Bind-mount a host directory as the pack cache (`MOCKLY_CACHE_DIR`); the container's UID 65532 must be able to write to it for downloads and `--frozen-lockfile`. |
| `with_exposed_port/2` | Expose a port a pack's own server listens on — the pack's port plus its `:port_offset` (`Testcontainers.get_port(container, port)`). |

A pack's mocks are served on the ports the pack declares, plus its `:port_offset`:

```elixir
config =
  Container.new()
  |> Container.with_packs(["registry.example.com/acme/payments:^1.0.0"])
  |> Container.with_lock_file("test/mockly.lock")
  |> Container.with_frozen_lockfile()
  |> Container.with_registry_token("registry.example.com", System.fetch_env!("REGISTRY_TOKEN"))
  |> Container.with_exposed_port(8080)

{:ok, container} = Testcontainers.start_container(config)
payments = "http://localhost:#{Testcontainers.get_port(container, 8080)}"
```

A pack with a port of its own that may fire its webhooks:

```elixir
ref = "mockly-registry.acme.internal/orders-team/orders-api:^1.4.0"

config =
  Container.new()
  |> Container.with_pack(ref,
    port_offset: 100,          # the pack's HTTP port 8080 becomes 8180
    path_prefix: "/orders",
    allow: ["webhooks", "local-network"]
  )
  |> Container.with_exposed_port(8180)

{:ok, container} = Testcontainers.start_container(config)
{:ok, pack} = Container.pack_id(ref)
{:ok, calls} = Client.get_calls(Container.api_base_url(container), "create-order", pack: pack)
```

See [Limitations](index.md#limitations) for what the pack options can't do yet.

## Client functions

| Area | Functions |
|---|---|
| Mocks | `add_mock/2`, `list_mocks/1`, `update_mock/3`, `patch_mock/3`, `delete_mock/2` |
| State | `get_state/2`, `set_state/3`, `delete_state/3`, `reset/1` |
| Scenarios | `list_scenarios/1`, `create_scenario/2`, `get_scenario/3`, `update_scenario/3`, `delete_scenario/2`, `activate_scenario/3`, `deactivate_scenario/3`, `list_active_scenarios/1` |
| Faults | `set_fault/2`, `clear_fault/1` |
| Logs and calls | `get_logs/3`, `get_logs_count/3`, `clear_logs/1`, `get_calls/3`, `clear_calls/3`, `clear_all_calls/1`, `wait_for_calls/3` |

Ids are percent-encoded as one path segment (as JavaScript's
`encodeURIComponent` does), so an id holding `/`, `?` or `%` is sent intact.

`get_calls`, `clear_calls`, `wait_for_calls`, `get_logs`, `get_logs_count`,
`get_scenario`, `activate_scenario`, `deactivate_scenario`, `get_state`,
`set_state` and `delete_state` take an optional `pack: "host/namespace/name"`
keyword: a [mock pack](../packs/using-packs.md), sent as `?pack=`, to address
that pack's mock or scenario, or for the state functions that pack's own state
namespace. Left out (or `nil`), they address the local config:

```elixir
:ok = Client.activate_scenario(api, "payments-down", pack: "registry.example.com/acme/payments")
{:ok, _} = Client.set_state(api, %{"balance" => "0"}, pack: "registry.example.com/acme/payments")
```

## Testing the package

```sh
mix test                         # unit tests only, no Docker
mix test --include integration   # adds the Docker-backed integration test
```
