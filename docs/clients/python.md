# Mockly — Python Client

The Python client starts, controls, and stops a Mockly process from your pytest tests.

## Install

```sh
pip install mockly-driver
```

## Quickstart

```python
from mockly_driver import MocklyServer, Mock, MockRequest, MockResponse

server = MocklyServer.ensure()

server.add_mock(Mock(
    id="get-user",
    request=MockRequest(method="GET", path="/users/1"),
    response=MockResponse(
        status=200,
        body='{"id":1,"name":"Alice"}',
        headers={"Content-Type": "application/json"},
    ),
))

# Point your service under test at server.http_base
# e.g. "http://127.0.0.1:45678"

server.stop()
```

## Factory methods

| Method | Description |
|---|---|
| `MocklyServer.ensure(**install_kwargs)` | Downloads the binary if not present, then starts the server. **Recommended for most cases.** |
| `MocklyServer.create(scenarios=None)` | Starts using an already-installed binary. Raises `RuntimeError` if binary is not found. |

Both retry up to 3 times on ephemeral port conflicts.

## Configuration

```python
from mockly_driver import MocklyServer, Scenario, ScenarioPatch

server = MocklyServer.ensure(
    scenarios=[
        Scenario(
            id="payment-fail",
            name="Payment Failure",
            patches=[
                ScenarioPatch(mock_id="charge", status=503, body='{"error":"unavailable"}'),
            ],
        ),
    ],
)
```

### Starting with mock packs

`packs` declares [mock packs](../packs/using-packs.md) (the `ref` of a
`packs:` entry in `mockly.yaml`) to merge into the server at startup:

```python
server = MocklyServer.create(
    packs=["mockly-registry.acme.internal/payments-team/payments-api:^2.3.0"],
    lock_file="tests/mockly.lock",    # the project's committed lock
    # update_lock=True,               # write a changed lock back to lock_file
    frozen_lockfile="CI" in os.environ,
    registry_tokens={"mockly-registry.acme.internal": os.environ["ACME_REGISTRY_TOKEN"]},
)
```

| Keyword | Description |
|---|---|
| `packs` | Pack references, or `PackEntry(ref, port_offset=0, path_prefix=None, allow=())` items with [remaps](../packs/using-packs.md#remaps-path_prefix-and-port_offset) and [capabilities](../packs/using-packs.md#capabilities-allow), written to the generated config's `packs:` list. Entries are checked with mockly's own rules (`port_offset` 0–65534, a `path_prefix` such as `/orders`, known `allow` names) before anything starts. |
| `lock_file` | The project's `mockly.lock`. Copied next to the generated config before start, so the versions it pins are used. Starting fails when it does not exist, unless `update_lock` is set (the write-back then creates it). |
| `update_lock` | After a successful start, write the lock Mockly ended up with back to `lock_file` if it changed. Default `False`, so tests never rewrite a committed lock on their own; turn it on (or run `mockly fetch`) to pin new packs. |
| `frozen_lockfile` | `mockly start --frozen-lockfile`: fail unless the lock pins exactly the declared packs, and verify every pack against it. |
| `offline` | `mockly start --offline`: take packs from the lock and the local cache only. |
| `deny_yanked` | `mockly start --deny-yanked`: fail instead of warning when a pack version in use was [yanked](../packs/using-packs.md#yanked-and-deprecated-packs). Needs the network: combined with offline, starting fails before mockly runs. |
| `startup_timeout_ms` | How long each start attempt waits for the management API (default 10000; must be positive). A mockly still not ready by then fails the start at once (`TimeoutError`); only port conflicts are retried. |
| `registry_tokens` | Registry host (`host[:port]`) → token, set as `MOCKLY_REGISTRY_TOKEN_<HOST>` on the mockly process only (`registry_token_env_var(host)` gives the name). |

A pack that needs a port of its own and may fire its webhooks:

```python
from mockly_driver import MocklyServer, PackEntry, pack_id

ref = "mockly-registry.acme.internal/orders-team/orders-api:^1.4.0"
server = MocklyServer.create(
    packs=[PackEntry(ref, port_offset=100, path_prefix="/orders", allow=["webhooks", "local-network"])],
)
# The pack's HTTP port 8080 becomes 8180: http://127.0.0.1:8180/orders/...
calls = server.get_calls("create-order", pack=pack_id(ref))
```

`pack_id(ref)` returns the `host/namespace/name` id that `pack=` takes,
reading the reference as mockly does: a reference without a host resolves
against `MOCKLY_DEFAULT_REGISTRY_HOST`, else `mockly-packs.dever.dk`
(`pack_id(ref, default_host=...)` names it explicitly).

`ensure()` takes the same keywords. The pack cache is the usual one
(`MOCKLY_CACHE_DIR`, or the user cache directory), shared with the `mockly`
CLI. A pack's mocks are served on the ports the pack declares, plus its `port_offset` — an HTTP pack on
its own port is reachable at `http://127.0.0.1:<that port>`, not at
`server.http_base`. Address a pack's mocks, scenarios and state with
`pack="<host/namespace/name>"`.

## API reference

### Mocks

```python
from mockly_driver import Mock, MockRequest, MockResponse, MockResponsePatch

# Add a mock
server.add_mock(Mock(
    id="get-orders",
    request=MockRequest(
        method="GET",
        path="/orders",
        headers={"Authorization": "Bearer *"},
    ),
    response=MockResponse(
        status=200,
        body='[{"id":1}]',
        headers={"Content-Type": "application/json"},
        delay="100ms",
    ),
))

# Inspect the currently registered mocks
mocks = server.list_mocks()

# Replace a mock definition
updated = server.update_mock("get-orders", Mock(
    id="get-orders",
    request=MockRequest(method="GET", path="/orders"),
    response=MockResponse(
        status=200,
        body='[{"id":1},{"id":2}]',
        headers={"Content-Type": "application/json"},
    ),
))

# Patch only the response fields you want to change
patched = server.patch_mock("get-orders", MockResponsePatch(
    status=201,
    body='[]',
    headers={"X-Mock-Version": "v2"},
    delay="250ms",
))

# Remove a mock
server.delete_mock("get-orders")
```

### Scenarios

```python
from mockly_driver import Scenario, ScenarioPatch

created_scenario = server.create_scenario(Scenario(
    id="slow-checkout",
    name="Slow checkout",
    description="Used for retry-path tests",
    patches=[
        ScenarioPatch(mock_id="charge", status=503, delay="750ms"),
    ],
))

scenarios = server.list_scenarios()
loaded_scenario = server.get_scenario("slow-checkout")

updated_scenario = server.update_scenario("slow-checkout", Scenario(
    id=loaded_scenario.id,
    name="Slow checkout v2",
    description=loaded_scenario.description,
    patches=loaded_scenario.patches,
))

# Activate a scenario before exercising your service
server.activate_scenario("slow-checkout")
active_scenarios = server.list_active_scenarios()
print(active_scenarios.active)

# Deactivate or delete it when you're done
server.deactivate_scenario("slow-checkout")
server.delete_scenario("slow-checkout")
```

### Call verification

```python
summary = server.wait_for_calls("get-orders", count=2, timeout_seconds=5)
assert summary.count == 2

latest_calls = server.get_calls("get-orders")
print(latest_calls.calls[0].path)

server.clear_calls("get-orders")
server.clear_all_calls()
```

### State

```python
state = server.get_state()
print(state.get("order-status"))

updated_state = server.set_state({
    "order-status": "pending",
    "retry-count": "1",
})
print(updated_state["retry-count"])

server.delete_state("retry-count")
```

#### Mocks from a pack

A mock from a [mock pack](../packs/using-packs.md) is addressed by its id together with the pack's `host/namespace/name` (without a version), which the client sends as the [management API](../reference/management-api.md#call-verification-http)'s `?pack=`. Leave the pack out and the call addresses the local config's mock, as before; log entries carry `matched_source`, the pack the matched mock came from.

```python
pack = "registry.example.com/acme/payments"
summary = server.get_calls("get-orders", pack=pack)
server.wait_for_calls("get-orders", 1, 5, pack=pack)
server.clear_calls("get-orders", pack=pack)
logs = server.get_logs("get-orders", pack=pack)  # logs[0].matched_source == pack
```

`pack=` is keyword-only, on `get_calls`, `clear_calls`, `wait_for_calls`, `get_logs` and `get_logs_count`, in both `mockly-driver` and `mockly-testcontainers`.

#### Scenarios and state from a pack

`get_scenario`, `activate_scenario` and `deactivate_scenario` take the same `pack=` — a pack's scenario is read-only, but it can be activated and deactivated — and so do `get_state`, `set_state` and `delete_state`, which then address that pack's own state namespace (it shares nothing with the local state or another pack's), in both packages:

```python
server.activate_scenario("payments-down", pack=pack)
server.set_state({"balance": "0"}, pack=pack)
state = server.get_state(pack=pack)
server.deactivate_scenario("payments-down", pack=pack)
```

### Logs

```python
all_logs = server.get_logs()
matched_logs = server.get_logs("get-orders")

print(server.get_logs_count())
print(server.get_logs_count("get-orders"))
print(all_logs[0].path if all_logs else None)
print(matched_logs[0].matched_id if matched_logs else None)

server.clear_logs()
```

### Fault injection

```python
from mockly_driver import FaultConfig

# Add latency and override status codes on all requests
server.set_fault(FaultConfig(
    enabled=True,
    delay="500ms",
    status=503,
    error_rate=0.5,  # 50% of requests
))

# Remove the fault
server.clear_fault()
```

### Reset and stop

```python
# Reset all dynamic mocks, active scenarios, and faults; keeps startup config
server.reset()

# Kill the process
server.stop()
```

## Integration with pytest

### Session-scoped fixture (recommended)

```python
# conftest.py
import pytest
from mockly_driver import MocklyServer

@pytest.fixture(scope="session")
def mockly():
    server = MocklyServer.ensure()
    yield server
    server.stop()

@pytest.fixture(autouse=True)
def reset_mockly(mockly):
    yield
    mockly.reset()  # clean state between tests
```

```python
# test_payment.py
from mockly_driver import Mock, MockRequest, MockResponse

def test_returns_user(mockly):
    mockly.add_mock(Mock(
        id="get-user",
        request=MockRequest(method="GET", path="/users/1"),
        response=MockResponse(status=200, body='{"id":1,"name":"Alice"}'),
    ))
    # ... call your service at mockly.http_base ...

def test_handles_503_via_scenario(mockly):
    mockly.add_mock(Mock(
        id="charge",
        request=MockRequest(method="POST", path="/charge"),
        response=MockResponse(status=200, body='{"ok":true}'),
    ))
    mockly.activate_scenario("payment-fail")
    # ... assert your service handles 503 gracefully ...
```

### Per-test server

```python
@pytest.fixture
def isolated_mockly():
    server = MocklyServer.ensure()
    yield server
    server.stop()

def test_isolated(isolated_mockly):
    isolated_mockly.add_mock(...)
```

## Server properties

| Attribute | Description |
|---|---|
| `server.http_base` | Base URL of the mock HTTP server, e.g. `http://127.0.0.1:45123` |
| `server.api_base` | Base URL of the management API, e.g. `http://127.0.0.1:45124` |
| `server.http_port` | Numeric HTTP port |
| `server.api_port` | Numeric API port |

## Testcontainers

Mockly also ships a Docker-backed Python testcontainers module: `mockly-testcontainers`.

Use it instead of the driver when you want Docker-managed lifecycle, no local binary download, and the same container image in local tests and CI.

### Install

```sh
pip install mockly-testcontainers
```

### Example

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

### Key API

- `MocklyContainer.with_inline_config(yaml)`
- `with_options(MocklyServerOptions(packs=..., lock_file=..., frozen_lockfile=..., offline=..., deny_yanked=..., registry_tokens=..., cache_dir=..., exposed_ports=...))`:
  packs are appended to the config as `packs:`, the lock is copied to
  `/config/mockly.lock`, tokens go into the container environment, `cache_dir`
  is mounted as `MOCKLY_CACHE_DIR` (writable by UID 65532 for downloads and
  `--frozen-lockfile`), and `exposed_ports` exposes the ports a pack's own
  servers listen on — the pack's port plus its `port_offset` — (`get_exposed_port(port)`).
  An item of `packs` can be a `PackEntry(ref, port_offset, path_prefix, allow)`
- `pack_id(ref)`: the `host/namespace/name` that `pack=` takes; a host-less
  ref resolves against `mockly-packs.dever.dk`, since the container does not
  see your `MOCKLY_DEFAULT_REGISTRY_HOST`
- `get_http_base()` / `get_api_base()`
- `add_mock`, `delete_mock`, `reset`
- `activate_scenario`, `deactivate_scenario`
- `set_fault`, `clear_fault`

### Requirements

- Python 3.10+
- Docker

See `clients/python-testcontainers/README.md` for the full module reference.
