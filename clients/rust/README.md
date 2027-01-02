# mockly-driver

Rust client for [Mockly](https://github.com/dever-labs/mockly) — a fast HTTP mock server for integration testing.

## Features

- Start and stop a local Mockly process from test code
- Register, delete, and reset HTTP mocks
- Activate and deactivate test scenarios
- Inject network faults (delay, error rate, status override)
- Automatic binary download (or point at a pre-staged binary)
- Synchronous API — works with standard `#[test]` without any async runtime

## Installation

```toml
[dev-dependencies]
mockly-driver = "0.19.0" # x-release-please-version
```

## Quick start

```rust
use mockly_driver::{MocklyServer, ServerOptions, Mock, MockRequest, MockResponse, InstallOptions};
use std::collections::HashMap;

#[test]
fn test_get_users() {
    // Start server (downloads binary on first run)
    let mut server = MocklyServer::ensure(
        ServerOptions::default(),
        InstallOptions::default(),
    ).expect("start mockly");

    // Register a mock
    server.add_mock(&Mock {
        id: "get-users".into(),
        request: MockRequest {
            method: "GET".into(),
            path: "/users".into(),
            headers: HashMap::new(),
        },
        response: MockResponse {
            status: 200,
            body: Some(r#"[{"id":1}]"#.into()),
            headers: [("Content-Type".into(), "application/json".into())].into(),
            delay: None,
        },
    }).expect("add mock");

    // Hit the mock server
    let resp = reqwest::blocking::get(
        format!("{}/users", server.http_base)
    ).expect("request");
    assert_eq!(resp.status(), 200);

    server.stop().expect("stop");
}
```

## Environment variables

| Variable | Description |
|---|---|
| `MOCKLY_BINARY_PATH` | Absolute path to a pre-staged binary |
| `MOCKLY_DOWNLOAD_BASE_URL` | Base URL override (Artifactory / mirrors); the mirror must also serve each version's `checksums.txt`, which every download is verified against |
| `MOCKLY_VERSION` | Version override (default: `v0.19.0`<!-- x-release-please-version -->) |
| `MOCKLY_NO_INSTALL` | Return an error instead of downloading |
| `MOCKLY_ALLOW_INSECURE_DOWNLOAD` | Set to `1` to allow downloading over plain http (an `http://` mirror, or a redirect to one). Refused otherwise |
| `HTTPS_PROXY` / `HTTP_PROXY` | Proxy for downloads (handled by reqwest) |

## API

### `MocklyServer`

| Method | Description |
|---|---|
| `MocklyServer::create(opts)` | Start with an already-installed binary |
| `MocklyServer::ensure(opts, install_opts)` | Install binary if needed, then start |
| `MocklyServer::create_with_packs(opts, packs)` / `ensure_with_packs(opts, packs, install_opts)` | The same, with mock packs (see below) |
| `server.stop()` | Kill the process |
| `server.add_mock(&mock)` | `POST /api/mocks/http` |
| `server.delete_mock(id)` | `DELETE /api/mocks/http/{id}` |
| `server.reset()` | `POST /api/reset` |
| `server.activate_scenario(id)` | `POST /api/scenarios/{id}/activate` |
| `server.deactivate_scenario(id)` | `POST /api/scenarios/{id}/deactivate` |
| `server.set_fault(&config)` | `POST /api/fault/http` |
| `server.clear_fault()` | `DELETE /api/fault` |

Each helper that addresses a mock, scenario or state has an `*_in_pack` twin taking `pack: Option<&str>` first — `get_calls_in_pack`, `clear_calls_in_pack`, `wait_for_calls_in_pack`, `get_logs_in_pack`, `get_logs_count_in_pack`, `get_scenario_in_pack`, `activate_scenario_in_pack`, `deactivate_scenario_in_pack`, `get_state_in_pack`, `set_state_in_pack` and `delete_state_in_pack`. The pack is a [mock pack](https://github.com/dever-labs/mockly/blob/main/docs/packs/using-packs.md)'s `host/namespace/name`, sent as `?pack=`; the state twins address that pack's own state namespace. `None` means the local config's:

```rust
server.activate_scenario_in_pack(Some("registry.example.com/acme/payments"), "payments-down")?;
```

`PackOptions` declares mock packs for the generated config: `packs` (references as in a `packs:` entry's `ref`), `lock_file` (the project's `mockly.lock`, copied next to that config before start so its pins are used), `update_lock` (write a changed lock back; off by default), `frozen_lockfile`, `offline` and `deny_yanked` (`--frozen-lockfile` / `--offline` / `--deny-yanked`) and `registry_tokens` (host → token, set as `MOCKLY_REGISTRY_TOKEN_<HOST>` on the mockly process only). A pack's mocks are served on the ports the pack declares.

```rust
let server = MocklyServer::create_with_packs(
    ServerOptions::default(),
    PackOptions {
        packs: vec!["registry.example.com/acme/payments:^1.0.0".into()],
        lock_file: Some("tests/mockly.lock".into()),
        frozen_lockfile: true,
        ..Default::default()
    },
)?;
```

`pack_entries` takes packs with remaps and capabilities — `PackEntry::new(ref).port_offset(..).path_prefix(..).allow([..])` (`ALLOW_WEBHOOKS`, `ALLOW_SNMP_TRAPS`, `ALLOW_LOCAL_NETWORK`, `ALLOW_GLOBAL_FAULTS`) — written after `packs` and checked with mockly's own rules before anything starts. `pack_id(ref)` turns a reference into the `host/namespace/name` the `*_in_pack` helpers take (a host-less ref resolves against `MOCKLY_DEFAULT_REGISTRY_HOST`, else `mockly-packs.dever.dk`):

```rust
use mockly_driver::{pack_id, PackEntry, ALLOW_WEBHOOKS};

let reference = "registry.example.com/acme/hooks:^1.0.0";
let server = MocklyServer::create_with_packs(
    ServerOptions::default(),
    PackOptions {
        pack_entries: vec![PackEntry::new(reference)
            .port_offset(100) // the pack's port 8080 is served on 8180
            .path_prefix("/hooks")
            .allow([ALLOW_WEBHOOKS])],
        ..Default::default()
    },
)?;
let pack = pack_id(reference)?; // "registry.example.com/acme/hooks"
let calls = server.get_calls_in_pack(Some(&pack), "hook")?;
```

`MocklyServer` also implements `Drop`, so the process is killed automatically when it goes out of scope.

### `install(opts) -> Result<PathBuf>`

Download (or locate) the Mockly binary.

### `get_free_port() -> Result<u16>`

Bind to `127.0.0.1:0` and return the OS-assigned port. Useful for custom setups.

## License

MIT
