# mockly-testcontainers

Run Mockly in Docker-backed Python tests with `testcontainers-python`.

The package starts `ghcr.io/dever-labs/mockly:latest`, waits for the management API to be ready, and provides helpers for mocks, scenarios, faults, and logs.

## Requirements

- Python 3.10+
- Docker

## Install

```sh
pip install mockly-testcontainers
```

## Quickstart

```python
import urllib.request

from mockly_testcontainers import Mock, MockRequest, MockResponse, MocklyContainer

with MocklyContainer() as container:
    container.add_mock(
        Mock(
            id="get-user",
            request=MockRequest(method="GET", path="/users/1"),
            response=MockResponse(status=200, body='{"id":1}'),
        )
    )

    with urllib.request.urlopen(f"{container.get_http_base()}/users/1") as response:
        assert response.status == 200
        assert response.read().decode() == '{"id":1}'
```

## When to use the testcontainers module

Use `mockly-testcontainers` when you want Docker-managed lifecycle, no native binary download, or the same Mockly image in local tests and CI.

Use `mockly-driver` when you want to run the native Mockly binary directly from Python.

## Construction and configuration

`MocklyContainer` extends `testcontainers.core.container.DockerContainer`.

| API | Description |
|---|---|
| `MocklyContainer(image=DEFAULT_IMAGE)` | Create a container using the default Mockly image, or override it with another image name. |
| `with_inline_config(yaml)` | Replace `/config/mockly.yaml` with inline YAML before startup. |
| `start()` | Start the container and wait for the management API. |
| `stop()` | Stop the container and clean up the generated config file. |

### Mock packs

`with_options(MocklyServerOptions(...))` also takes `packs` (appended to the config — generated or inline — as `packs:`), `lock_file` (a host path copied to `/config/mockly.lock`), `frozen_lockfile`, `offline`, `deny_yanked`, `registry_tokens` (host → token, set as `MOCKLY_REGISTRY_TOKEN_<HOST>` in the container), `cache_dir` (a host directory mounted as the pack cache, `MOCKLY_CACHE_DIR`; the container's UID 65532 must be able to write to it for downloads and `--frozen-lockfile`) and `exposed_ports` (ports a pack's own servers listen on):

```python
options = MocklyServerOptions(
    packs=["registry.example.com/acme/payments:^1.0.0"],
    lock_file="tests/mockly.lock",
    frozen_lockfile=True,
    offline=True,
    cache_dir="/ci/cache/mockly",
    exposed_ports=[8080],
)
with MocklyContainer().with_options(options) as container:
    payments = f"http://{container.get_container_host_ip()}:{container.get_exposed_port(8080)}"
```

An item of `packs` can also be a `PackEntry(ref, port_offset=0, path_prefix=None, allow=())`, checked with mockly's own rules in `with_options` (`ValueError`). A pack's ports move by its `port_offset`, so expose the moved port. `pack_id(ref)` gives the `host/namespace/name` that `pack=` takes; a host-less ref resolves against `mockly-packs.dever.dk` (the container does not see your `MOCKLY_DEFAULT_REGISTRY_HOST`; pass `default_host=` if you set it in the container):

```python
from mockly_testcontainers import MocklyContainer, MocklyServerOptions, PackEntry, pack_id

ref = "registry.example.com/acme/hooks:^1.0.0"
options = MocklyServerOptions(
    packs=[PackEntry(ref, port_offset=100, allow=["webhooks"])],
    exposed_ports=[8180],  # the pack's 8080 + 100
)
with MocklyContainer().with_options(options) as container:
    hooks = f"http://{container.get_container_host_ip()}:{container.get_exposed_port(8180)}"
    container.wait_for_calls("hook", 1, 5, pack=pack_id(ref))
```

### Custom YAML config

```python
with MocklyContainer().with_inline_config("""mockly:
  api:
    port: 9091
protocols:
  http:
    enabled: true
    port: 8090
""") as container:
    ...
```

## Management methods

| Method | Description |
|---|---|
| `get_http_base()` | Base URL of the mock HTTP server. |
| `get_api_base()` | Base URL of the management API. |
| `add_mock(mock)` | Register a dynamic HTTP mock. |
| `delete_mock(mock_id)` | Delete a mock by ID. |
| `reset()` | Remove dynamic mocks, deactivate scenarios, and clear faults. |
| `activate_scenario(scenario_id, *, pack=None)` | Activate a configured scenario. |
| `deactivate_scenario(scenario_id, *, pack=None)` | Deactivate a configured scenario. |
| `get_scenario(scenario_id, *, pack=None)` | Read a scenario by ID. |
| `get_state(*, pack=None)` / `set_state(kv_map, *, pack=None)` / `delete_state(key, *, pack=None)` | Read, write and delete state keys. |
| `set_fault(config)` | Apply a global HTTP fault. |
| `clear_fault()` | Remove the active fault. |
| `get_logs(matched_id=None, *, pack=None)` | Read request logs. |
| `clear_logs()` | Clear stored request logs. |
| `get_calls(mock_id, *, pack=None)` / `clear_calls(mock_id, *, pack=None)` / `wait_for_calls(mock_id, count, timeout_seconds, *, pack=None)` | Recorded calls of one mock. |

The keyword-only `pack=` is a [mock pack](https://github.com/dever-labs/mockly/blob/main/docs/packs/using-packs.md)'s `host/namespace/name`, sent as `?pack=`, to address that pack's mock or scenario — or, for the state helpers, that pack's own state namespace. Left out, the local config's:

```python
container.activate_scenario("payments-down", pack="registry.example.com/acme/payments")
```

## Exported types

The package exports these dataclasses:

- `Mock`
- `MockRequest`
- `MockResponse`
- `FaultConfig`
