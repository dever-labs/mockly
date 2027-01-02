# mockly-testcontainers

Run Mockly in Docker-backed Rust tests with `testcontainers`.

The crate starts `ghcr.io/dever-labs/mockly:latest`, waits for the management API to be ready, and exposes helper methods for mocks, scenarios, faults, and logs.

## Requirements

- Rust 1.85+
- Docker

## Install

Add this to `Cargo.toml`:

```toml
[dev-dependencies]
mockly-testcontainers = "0.19.0" # x-release-please-version
reqwest = { version = "0.12", features = ["blocking"] }
testcontainers = { version = "0.29", features = ["blocking", "http_wait"] }
```

## Quickstart

```rust
use mockly_testcontainers::{Mock, MockRequest, MockResponse, MocklyContainer, MocklyImage};
use testcontainers::runners::SyncRunner;

#[test]
fn returns_mocked_user() -> Result<(), Box<dyn std::error::Error>> {
    let container = MocklyContainer::new(MocklyImage::default().start()?);

    container.add_mock(&Mock {
        id: "get-user".into(),
        request: MockRequest { method: "GET".into(), path: "/users/1".into(), headers: Default::default() },
        response: MockResponse { status: 200, body: Some(r#"{"id":1}"#.into()), headers: Default::default(), delay: None },
    })?;

    let response = reqwest::blocking::get(format!("{}/users/1", container.http_base()))?;
    assert_eq!(response.status().as_u16(), 200);
    assert_eq!(response.text()?, r#"{"id":1}"#);
    Ok(())
}
```

## When to use the testcontainers module

Use `mockly-testcontainers` when you want Docker-managed lifecycle, no native binary download, or the same Mockly image in local tests and CI.

Use `mockly-driver` when you prefer starting the native Mockly binary directly from the test process.

## Core types

### `MocklyImage`

Use `MocklyImage` to configure how the Docker image is started.

| Method | Description |
|---|---|
| `MocklyImage::default()` | Use `ghcr.io/dever-labs/mockly:latest` with the default config. |
| `with_tag(tag)` | Override the image tag. |
| `with_inline_config(yaml)` | Replace `/config/mockly.yaml` with inline YAML. |
| `with_pack(ref)` | Append a mock pack to the config as a top-level `packs:` block (default or inline config). Panics if the inline config has a `packs:` block of its own: list every pack in one place. |
| `with_pack_entry(PackEntry)` | The same for a pack with remaps and capabilities (`PackEntry::new(ref).port_offset(100).path_prefix("/hooks").allow([ALLOW_WEBHOOKS])`). Panics on an entry mockly would refuse (`PackEntry::validate`). |
| `pack_id(ref)?` | The `host/namespace/name` the `*_in_pack` helpers take. A host-less ref resolves against `mockly-packs.dever.dk`: the container does not see your `MOCKLY_DEFAULT_REGISTRY_HOST` (use `pack_id_with_default_host` if you set it in the container). |
| `with_lock_file(path)` / `try_with_lock_file(path)?` | Copy the project's `mockly.lock` to `/config/mockly.lock`, next to the config. A file that can't be read (e.g. does not exist) panics, or is an `Err` with the `try_` form. |
| `with_frozen_lockfile()` / `with_offline()` / `with_deny_yanked()` | Pass `--frozen-lockfile` / `--offline` / `--deny-yanked` to `mockly start`. Offline with deny-yanked panics; `try_with_offline()?` / `try_with_deny_yanked()?` return an `Err` instead. |
| `with_registry_token(host, token)?` | Set `MOCKLY_REGISTRY_TOKEN_<HOST>` in the container's environment. |
| `with_cache_dir(path)` | Bind-mount a host directory as the pack cache (`MOCKLY_CACHE_DIR`); the container's UID 65532 must be able to write to it for downloads and `--frozen-lockfile`. |
| `with_exposed_port(port)` | Expose a port a pack's own server listens on — the pack's port plus its `port_offset`, e.g. `8180` for a pack on 8080 with `.port_offset(100)` (`inner().get_host_port_ipv4(port)`). |

### `MocklyContainer`

`MocklyContainer` wraps `testcontainers::core::Container<MocklyImage>` and provides Mockly-specific helpers.

| Method | Description |
|---|---|
| `new(container)` | Wrap a started Testcontainers container. |
| `inner()` / `into_inner()` | Access the underlying Testcontainers container. |
| `http_port()` / `api_port()` | Read the mapped host ports. |
| `http_base()` / `api_base()` | Read the mock HTTP and management API base URLs. |
| `add_mock(&Mock)` | Register a dynamic HTTP mock. |
| `delete_mock(id)` | Delete a mock by ID. |
| `reset()` | Remove dynamic mocks, deactivate scenarios, and clear faults. |
| `activate_scenario(id)` | Activate a configured scenario. |
| `deactivate_scenario(id)` | Deactivate a configured scenario. |
| `set_fault(&FaultConfig)` | Apply a global HTTP fault. |
| `clear_fault()` | Remove the active fault. |
| `get_logs()` | Read request logs as JSON. |
| `clear_logs()` | Clear stored request logs. |

Each helper that addresses a mock, scenario or state has an `*_in_pack` twin taking `pack: Option<&str>` first — `get_calls_in_pack`, `clear_calls_in_pack`, `wait_for_calls_in_pack`, `get_logs_in_pack`, `get_logs_count_in_pack`, `get_scenario_in_pack`, `activate_scenario_in_pack`, `deactivate_scenario_in_pack`, `get_state_in_pack`, `set_state_in_pack` and `delete_state_in_pack`. The pack is a [mock pack](https://github.com/dever-labs/mockly/blob/main/docs/packs/using-packs.md)'s `host/namespace/name`, sent as `?pack=`; the state twins address that pack's own state namespace. `None` means the local config's:

```rust
mockly.activate_scenario_in_pack(Some("registry.example.com/acme/payments"), "payments-down")?;
```

### Custom YAML config

```rust
use mockly_testcontainers::{MocklyContainer, MocklyImage};
use testcontainers::runners::SyncRunner;

let container = MocklyContainer::new(
    MocklyImage::default()
        .with_inline_config(r#"mockly:
  api:
    port: 9091
protocols:
  http:
    enabled: true
    port: 8090
"#)
        .start()?,
);
```
