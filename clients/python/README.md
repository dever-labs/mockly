# mockly-driver

Python client for [Mockly](https://github.com/dever-labs/mockly) — download, start, and control a Mockly mock HTTP server from your Python/pytest test suite.

---

## Table of Contents

- [Installation](#installation)
- [Quick Start](#quick-start)
- [API Reference](#api-reference)
- [Environment Variables](#environment-variables)
- [Proxy / Artifactory / Air-gap](#proxy--artifactory--air-gap)
- [CLI](#cli)

---

## Installation

```bash
pip install mockly-driver
```

Then download the Mockly binary once:

```bash
mockly-install
# binary is placed in ./bin/mockly (or ./bin/mockly.exe on Windows)
```

---

## Quick Start

### pytest fixture

```python
import pytest
from mockly_driver import MocklyServer, Mock, MockRequest, MockResponse

@pytest.fixture(scope="session")
def mockly():
    # Downloads binary if needed, then starts the server
    server = MocklyServer.ensure()
    yield server
    server.stop()

def test_my_service(mockly):
    mockly.add_mock(Mock(
        id="get-users",
        request=MockRequest(method="GET", path="/users"),
        response=MockResponse(status=200, body='[{"id":1}]',
                              headers={"Content-Type": "application/json"}),
    ))

    # Your service under test talks to mockly.http_base
    import urllib.request
    with urllib.request.urlopen(f"{mockly.http_base}/users") as resp:
        assert resp.status == 200

    mockly.reset()
```

### Scenarios

```python
from mockly_driver import Scenario, ScenarioPatch

server = MocklyServer.ensure(
    scenarios=[
        Scenario(
            id="slow-api",
            name="Slow API",
            patches=[ScenarioPatch(mock_id="get-users", delay="2s")],
        )
    ]
)

server.activate_scenario("slow-api")
# ... run slow-path tests ...
server.deactivate_scenario("slow-api")
```

### Faults

```python
from mockly_driver import FaultConfig

server.set_fault(FaultConfig(enabled=True, status=503, error_rate=0.5))
# ... run fault-tolerance tests ...
server.clear_fault()
```

---

## API Reference

### `MocklyServer.ensure(scenarios=None, **install_kwargs) -> MocklyServer`

Downloads the binary (if not already present) and starts the server.
`install_kwargs` are forwarded to `install()` — see below.

### `MocklyServer.create(scenarios=None, *, packs=None, lock_file=None, update_lock=False, frozen_lockfile=False, offline=False, deny_yanked=False, registry_tokens=None) -> MocklyServer`

Starts the server using an already-installed binary.
Raises `RuntimeError` if no binary is found.

`packs` (references as in a `packs:` entry's `ref`) are written to the generated config. `lock_file` is the project's `mockly.lock`, copied next to that config before start so its pins are used; `update_lock=True` writes a changed lock back (off by default). `frozen_lockfile`, `offline` and `deny_yanked` pass `--frozen-lockfile` / `--offline` / `--deny-yanked`, and `registry_tokens` (host → token) sets `MOCKLY_REGISTRY_TOKEN_<HOST>` on the mockly process only. A pack's mocks are served on the ports the pack declares. `ensure()` takes the same keywords.

```python
server = MocklyServer.create(
    packs=["registry.example.com/acme/payments:^1.0.0"],
    lock_file="tests/mockly.lock",
    frozen_lockfile=True,
    registry_tokens={"registry.example.com": os.environ["REGISTRY_TOKEN"]},
)
```

An item of `packs` can also be a `PackEntry(ref, port_offset=0, path_prefix=None, allow=())` to give the pack a port of its own, confine it to a path prefix, or grant it capabilities (`"webhooks"`, `"snmp-traps"`, `"local-network"`, `"global-faults"`); entries are checked with mockly's own rules before anything starts (`ValueError`). `pack_id(ref)` turns a reference into the `host/namespace/name` that `pack=` takes (a host-less ref resolves against `MOCKLY_DEFAULT_REGISTRY_HOST`, else `mockly-packs.dever.dk`):

```python
from mockly_driver import MocklyServer, PackEntry, pack_id

ref = "registry.example.com/acme/hooks:^1.0.0"
server = MocklyServer.create(packs=[PackEntry(ref, port_offset=100, path_prefix="/hooks", allow=["webhooks"])])
# The pack's port 8080 is served on 8180, its mocks under /hooks.
calls = server.get_calls("hook", pack=pack_id(ref))  # pack "registry.example.com/acme/hooks"
```

### `server.stop() -> None`

Kills the Mockly process and removes the temp config file.

### `server.add_mock(mock: Mock) -> None`

Registers a new HTTP mock at runtime.

```python
Mock(
    id="my-mock",
    request=MockRequest(method="POST", path="/echo",
                        headers={"X-Api-Key": "secret"}),
    response=MockResponse(status=201, body='{"ok":true}',
                          headers={"Content-Type": "application/json"},
                          delay="10ms"),
)
```

### `server.delete_mock(mock_id: str) -> None`

Removes a previously registered mock by ID.

### `server.reset() -> None`

Removes all dynamic mocks, deactivates all scenarios, and clears any active fault.

### `server.activate_scenario(scenario_id: str, *, pack: str | None = None) -> None`

Activates a pre-configured scenario.

### `server.deactivate_scenario(scenario_id: str, *, pack: str | None = None) -> None`

Deactivates a scenario.

### Mock packs

`get_calls`, `clear_calls`, `wait_for_calls`, `get_logs`, `get_logs_count`, `get_scenario`, `activate_scenario`, `deactivate_scenario`, `get_state`, `set_state` and `delete_state` take a keyword-only `pack=`: a [mock pack](https://github.com/dever-labs/mockly/blob/main/docs/packs/using-packs.md)'s `host/namespace/name`, sent as `?pack=`. A pack's scenario is read-only but can be activated and deactivated; the state helpers then address that pack's own state namespace. Left out, the local config's.

```python
pack = "registry.example.com/acme/payments"
server.activate_scenario("payments-down", pack=pack)
server.set_state({"balance": "0"}, pack=pack)
```

### `server.set_fault(config: FaultConfig) -> None`

Enables a fault injection policy.

```python
FaultConfig(
    enabled=True,
    delay="200ms",        # add latency to all responses
    status=503,  # force every response to 503
    error_rate=0.3,       # randomly fail 30% of requests
)
```

### `server.clear_fault() -> None`

Removes the active fault policy.

### `install(version=None, base_url=None, bin_dir=None, force=False) -> str`

Downloads the Mockly binary for the current platform. Returns the path.

### `get_binary_path(bin_dir=None) -> str | None`

Returns the path to an existing binary, or `None` if not found.

---

## Environment Variables

| Variable | Description | Default |
|---|---|---|
| `MOCKLY_BINARY_PATH` | Absolute path to a pre-staged binary — skips all download logic | — |
| `MOCKLY_VERSION` | Binary version to download | `v0.18.0`<!-- x-release-please-version --> |
| `MOCKLY_DOWNLOAD_BASE_URL` | Override the GitHub releases base URL (for mirrors/Artifactory) | `https://github.com/dever-labs/mockly/releases/download` |
| `MOCKLY_NO_INSTALL` | If set, `install()` raises `RuntimeError` instead of downloading | — |
| `MOCKLY_ALLOW_INSECURE_DOWNLOAD` | Set to `1` to allow downloading over plain http (an `http://` mirror, or a redirect to one). Refused otherwise | — |
| `HTTPS_PROXY` / `HTTP_PROXY` | Route downloads through an HTTP proxy | — |

---

## Proxy / Artifactory / Air-gap

### HTTP/HTTPS proxy

```bash
export HTTPS_PROXY=http://proxy.corp.example.com:3128
mockly-install
```

### Internal mirror / Artifactory

Set `MOCKLY_DOWNLOAD_BASE_URL` to your internal artifact repository:

```bash
export MOCKLY_DOWNLOAD_BASE_URL=https://artifactory.corp.example.com/mockly/releases/download
mockly-install
```

Every download is verified against the release's `checksums.txt`, so a mirror must serve it next to the binaries (`<base>/<version>/checksums.txt`); a missing file, an unlisted asset or a mismatch fails the install.

Downloads must use https, redirects included: an `http://` base URL, or a redirect to http, is refused unless `MOCKLY_ALLOW_INSECURE_DOWNLOAD=1` is set (exactly `1`; over http, `checksums.txt` comes over the same unprotected connection, so it proves nothing).

### Air-gap / pre-staged binary

Copy the binary for your platform to a known location and set:

```bash
export MOCKLY_BINARY_PATH=/opt/mockly/mockly
export MOCKLY_NO_INSTALL=1   # optional: prevents accidental downloads
```

---

## CLI

```
mockly-install [--version VERSION] [--base-url URL] [--bin-dir DIR] [--force]
```

Downloads the platform binary to `<bin-dir>/mockly[.exe]` (default: `./bin/`).

---

## License

MIT © dever-labs
