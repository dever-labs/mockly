# Mockly — Rust Client

The Rust client starts, controls, and stops a Mockly process from your Rust tests.

## Install

Add to `Cargo.toml`:

```toml
[dev-dependencies]
mockly-driver = "0.18.0" # x-release-please-version
```

## Quickstart

```rust
use mockly_driver::{MocklyServer, ServerOptions, Mock, Request, Response};

#[test]
fn test_my_service() {
    let mut server = MocklyServer::ensure(
        ServerOptions::default(),
        Default::default(),
    ).unwrap();

    server.add_mock(&Mock {
        id: "get-user".into(),
        request: Request { method: "GET".into(), path: "/users/1".into(), ..Default::default() },
        response: Response {
            status: 200,
            body: Some(r#"{"id":1,"name":"Alice"}"#.into()),
            headers: [("Content-Type".into(), "application/json".into())].into(),
            ..Default::default()
        },
    }).unwrap();

    // Point your service under test at server.http_base
    // e.g. "http://127.0.0.1:45678"

    server.stop().unwrap();
}
```

`MocklyServer` implements `Drop` — the process is killed automatically when the server goes out of scope.

## Factory methods

| Method | Description |
|---|---|
| `MocklyServer::ensure(opts, install_opts)` | Downloads the binary if not present, then starts the server. **Recommended for most cases.** |
| `MocklyServer::create(opts)` | Starts using an already-installed binary. Returns `Err` if the binary is not found. |

Both retry up to 3 times on ephemeral port conflicts.

## Configuration

```rust
use mockly_driver::{MocklyServer, ServerOptions, Scenario, ScenarioPatch};

let mut server = MocklyServer::ensure(
    ServerOptions {
        scenarios: vec![
            Scenario {
                id: "payment-fail".into(),
                name: "Payment Failure".into(),
                patches: vec![
                    ScenarioPatch {
                        mock_id: "charge".into(),
                        status: Some(503),
                        body: Some(r#"{"error":"unavailable"}"#.into()),
                        delay: None,
                    },
                ],
            },
        ],
    },
    Default::default(),
).unwrap();
```

### Starting with mock packs

`create_with_packs` / `ensure_with_packs` take a `PackOptions` next to the
`ServerOptions` and merge [mock packs](../packs/using-packs.md) into the
server at startup:

```rust
use mockly_driver::{MocklyServer, PackOptions, ServerOptions};
use std::collections::HashMap;

let server = MocklyServer::create_with_packs(
    ServerOptions::default(),
    PackOptions {
        packs: vec!["mockly-registry.acme.internal/payments-team/payments-api:^2.3.0".into()],
        lock_file: Some("tests/mockly.lock".into()), // the project's committed lock
        // update_lock: true,                         // write a changed lock back
        frozen_lockfile: std::env::var("CI").is_ok(),
        registry_tokens: HashMap::from([(
            "mockly-registry.acme.internal".to_string(),
            std::env::var("ACME_REGISTRY_TOKEN").unwrap(),
        )]),
        ..Default::default()
    },
)?;
```

| Field | Description |
|---|---|
| `packs` | Pack references (the `ref` of a `packs:` entry), written to the generated config's `packs:` list. |
| `pack_entries` | Packs with [remaps](../packs/using-packs.md#remaps-path_prefix-and-port_offset) and [capabilities](../packs/using-packs.md#capabilities-allow), written after `packs`: `PackEntry::new(ref)` with `.port_offset(u32)` (0–65534), `.path_prefix("/orders")` and `.allow([ALLOW_WEBHOOKS, ..])`. Checked with mockly's own rules (`PackEntry::validate`) before anything starts. |
| `lock_file` | The project's `mockly.lock`. Copied next to the generated config before start, so the versions it pins are used. Starting fails when it does not exist, unless `update_lock` is set (the write-back then creates it). |
| `update_lock` | After a successful start, write the lock Mockly ended up with back to `lock_file` if it changed. Off by default, so tests never rewrite a committed lock on their own; turn it on (or run `mockly fetch`) to pin new packs. |
| `frozen_lockfile` | `mockly start --frozen-lockfile`: fail unless the lock pins exactly the declared packs, and verify every pack against it. |
| `offline` | `mockly start --offline`: take packs from the lock and the local cache only. |
| `deny_yanked` | `mockly start --deny-yanked`: fail instead of warning when a pack version in use was [yanked](../packs/using-packs.md#yanked-and-deprecated-packs). Needs the network: combined with offline, starting fails before mockly runs. |
| `startup_timeout` | How long each start attempt waits for the management API (`None`: 5 seconds; zero is an error). |
| `registry_tokens` | Registry host (`host[:port]`) → token, set as `MOCKLY_REGISTRY_TOKEN_<HOST>` on the mockly process only (`registry_token_env_var(host)` gives the name). `PackOptions`'s `Debug` never prints them. |

A pack that needs a port of its own and may fire its webhooks:

```rust
use mockly_driver::{pack_id, PackEntry, ALLOW_LOCAL_NETWORK, ALLOW_WEBHOOKS};

let reference = "mockly-registry.acme.internal/orders-team/orders-api:^1.4.0";
let server = MocklyServer::create_with_packs(
    ServerOptions::default(),
    PackOptions {
        pack_entries: vec![PackEntry::new(reference)
            .port_offset(100) // the pack's HTTP port 8080 becomes 8180
            .path_prefix("/orders")
            .allow([ALLOW_WEBHOOKS, ALLOW_LOCAL_NETWORK])],
        ..Default::default()
    },
)?;
let calls = server.get_calls_in_pack(Some(&pack_id(reference)?), "create-order")?;
```

`pack_id(ref)` returns the `host/namespace/name` id the `*_in_pack` helpers
take, reading the reference as mockly does: a reference without a host
resolves against `MOCKLY_DEFAULT_REGISTRY_HOST`, else `mockly-packs.dever.dk`
(`pack_id_with_default_host(ref, host)` names it explicitly).

The pack cache is the usual one (`MOCKLY_CACHE_DIR`, or the user cache
directory), shared with the `mockly` CLI. A pack's mocks are served on the
ports the pack declares, plus its `port_offset` — an HTTP pack on its own port is reachable at
`http://127.0.0.1:<that port>`, not at `server.http_base`.

## API reference

### Mocks

```rust
use mockly_driver::{Mock, MockRequest, MockResponse, MockResponsePatch};
use std::collections::HashMap;

// Add a mock
server.add_mock(&Mock {
    id: "get-orders".into(),
    request: MockRequest {
        method: "GET".into(),
        path: "/orders".into(),
        headers: HashMap::from([("Authorization".into(), "Bearer *".into())]),
    },
    response: MockResponse {
        status: 200,
        body: Some(r#"[{"id":1}]"#.into()),
        headers: HashMap::from([("Content-Type".into(), "application/json".into())]),
        delay: Some("100ms".into()),
    },
})?;

// Inspect the currently registered mocks
let mocks = server.list_mocks()?;

// Replace a mock definition
let updated = server.update_mock("get-orders", &Mock {
    id: "get-orders".into(),
    request: MockRequest {
        method: "GET".into(),
        path: "/orders".into(),
        headers: HashMap::new(),
    },
    response: MockResponse {
        status: 200,
        body: Some(r#"[{"id":1},{"id":2}]"#.into()),
        headers: HashMap::from([("Content-Type".into(), "application/json".into())]),
        delay: None,
    },
})?;

// Patch only the response fields you want to change
let patched = server.patch_mock("get-orders", &MockResponsePatch {
    status: Some(201),
    body: Some("[]".into()),
    headers: Some(HashMap::from([("X-Mock-Version".into(), "v2".into())])),
    delay: Some("250ms".into()),
})?;

// Remove a mock
server.delete_mock("get-orders")?;
```

### Scenarios

```rust
use mockly_driver::{Scenario, ScenarioPatch};

let created_scenario = server.create_scenario(&Scenario {
    id: "slow-checkout".into(),
    name: "Slow checkout".into(),
    description: Some("Used for retry-path tests".into()),
    patches: vec![ScenarioPatch {
        mock_id: "charge".into(),
        status: Some(503),
        body: None,
        headers: None,
        delay: Some("750ms".into()),
        disabled: None,
    }],
})?;

let scenarios = server.list_scenarios()?;
let loaded_scenario = server.get_scenario("slow-checkout")?;

let updated_scenario = server.update_scenario("slow-checkout", &Scenario {
    name: "Slow checkout v2".into(),
    ..loaded_scenario.clone()
})?;

// Activate a scenario before exercising your service
server.activate_scenario("slow-checkout")?;
let active_scenarios = server.list_active_scenarios()?;
println!("{:?}", active_scenarios.active);

// Deactivate or delete it when you're done
server.deactivate_scenario("slow-checkout")?;
server.delete_scenario("slow-checkout")?;
```

### Call verification

```rust
let summary = server.wait_for_calls("get-orders", 2, 5)?;
assert_eq!(summary.count, 2);

let latest_calls = server.get_calls("get-orders")?;
println!("{}", latest_calls.calls[0].path);

server.clear_calls("get-orders")?;
server.clear_all_calls()?;
```

### State

```rust
let state = server.get_state()?;
println!("{:?}", state.get("order-status"));

let updated_state = server.set_state(&HashMap::from([
    ("order-status".into(), "pending".into()),
    ("retry-count".into(), "1".into()),
]))?;
println!("{:?}", updated_state.get("retry-count"));

server.delete_state("retry-count")?;
```

#### Mocks from a pack

A mock from a [mock pack](../packs/using-packs.md) is addressed by its id together with the pack's `host/namespace/name` (without a version), which the client sends as the [management API](../reference/management-api.md#call-verification-http)'s `?pack=`. Leave the pack out and the call addresses the local config's mock, as before; log entries carry `matched_source`, the pack the matched mock came from.

```rust
let pack = Some("registry.example.com/acme/payments");
let summary = server.get_calls_in_pack(pack, "get-orders")?;
server.wait_for_calls_in_pack(pack, "get-orders", 1, 5)?;
server.clear_calls_in_pack(pack, "get-orders")?;
let logs = server.get_logs_in_pack(pack, Some("get-orders"))?; // logs[0].matched_source
```

`mockly-testcontainers` has the same `*_in_pack` methods; `None` means the local mock.

#### Scenarios and state from a pack

`get_scenario_in_pack`, `activate_scenario_in_pack` and `deactivate_scenario_in_pack` address a pack's scenario — read-only, but it can be activated and deactivated — and `get_state_in_pack`, `set_state_in_pack` and `delete_state_in_pack` that pack's own state namespace (it shares nothing with the local state or another pack's), in both crates:

```rust
server.activate_scenario_in_pack(pack, "payments-down")?;
server.set_state_in_pack(pack, &HashMap::from([("balance".to_string(), "0".to_string())]))?;
let state = server.get_state_in_pack(pack)?;
server.deactivate_scenario_in_pack(pack, "payments-down")?;
```

### Logs

```rust
let all_logs = server.get_logs(None)?;
let matched_logs = server.get_logs(Some("get-orders"))?;

let total_logs = server.get_logs_count(None)?;
let matched_count = server.get_logs_count(Some("get-orders"))?;
println!("{} {}", total_logs, matched_count);
println!("{:?}", all_logs.first().map(|entry| &entry.path));
println!("{:?}", matched_logs.first().and_then(|entry| entry.matched_id.as_deref()));

server.clear_logs()?;
```

### Fault injection

```rust
use mockly_driver::FaultConfig;

// Add latency and override status codes on all requests
server.set_fault(&FaultConfig {
    enabled: true,
    delay: Some("500ms".into()),
    status: Some(503),
    error_rate: Some(0.5), // 50% of requests
}).unwrap();

// Remove the fault
server.clear_fault().unwrap();
```

### Reset and stop

```rust
// Reset all dynamic mocks, active scenarios, and faults; keeps startup config
server.reset().unwrap();

// Kill the process (also called automatically on drop)
server.stop().unwrap();
```

## Integration with `#[test]`

### Shared server via `OnceLock`

```rust
use mockly_driver::{MocklyServer, ServerOptions};
use std::sync::{Mutex, OnceLock};

static SERVER: OnceLock<Mutex<MocklyServer>> = OnceLock::new();

fn server() -> &'static Mutex<MocklyServer> {
    SERVER.get_or_init(|| {
        let s = MocklyServer::ensure(ServerOptions::default(), Default::default()).unwrap();
        Mutex::new(s)
    })
}

#[test]
fn returns_user() {
    let mut s = server().lock().unwrap();
    s.reset().unwrap();
    s.add_mock(/* ... */).unwrap();
    // ...
}
```

### Per-test server (fully isolated)

```rust
#[test]
fn isolated_test() {
    let mut server = MocklyServer::ensure(
        ServerOptions::default(),
        Default::default(),
    ).unwrap();

    server.add_mock(/* ... */).unwrap();
    // server is stopped when it drops at end of scope
}
```

## Server properties

| Field | Description |
|---|---|
| `server.http_base` | Base URL of the mock HTTP server, e.g. `http://127.0.0.1:45123` |
| `server.api_base` | Base URL of the management API, e.g. `http://127.0.0.1:45124` |
| `server.http_port` | Numeric HTTP port |
| `server.api_port` | Numeric API port |

## Testcontainers

Mockly also ships a Docker-backed Rust testcontainers crate: `mockly-testcontainers`.

Use it instead of the driver when you want Docker-managed lifecycle, no local binary download, and the same container image in local tests and CI.

### Install

```toml
[dev-dependencies]
mockly-testcontainers = "0.18.0" # x-release-please-version
reqwest = { version = "0.12", features = ["blocking"] }
testcontainers = { version = "0.29", features = ["blocking", "http_wait"] }
```

### Example

```rust
use mockly_testcontainers::{Mock, MockRequest, MockResponse, MocklyContainer, MocklyImage};
use testcontainers::runners::SyncRunner;

#[test]
fn returns_user_from_container() -> Result<(), Box<dyn std::error::Error>> {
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

### Key API

- `MocklyImage::with_inline_config(yaml)`
- Mock packs: `with_pack(ref)` (appended to the config as `packs:`),
  `with_pack_entry(PackEntry)` (a pack with `port_offset`, `path_prefix` and
  `allow`), `mockly_testcontainers::pack_id(ref)` (the id the `*_in_pack`
  helpers take; a host-less ref resolves against `mockly-packs.dever.dk`, since
  the container does not see your `MOCKLY_DEFAULT_REGISTRY_HOST`),
  `with_lock_file(path)` (copied to `/config/mockly.lock`; panics if it can't be read,
  `try_with_lock_file(path)?` returns an `Err`),
  `with_frozen_lockfile()`, `with_offline()`, `with_deny_yanked()` (offline with deny-yanked
  panics; `try_with_offline()?` / `try_with_deny_yanked()?` return an `Err`), `with_registry_token(host, token)?`
  (container environment), `with_cache_dir(path)` (bind-mounted as
  `MOCKLY_CACHE_DIR`; writable by UID 65532 for downloads and
  `--frozen-lockfile`) and `with_exposed_port(port)` for ports a pack's own
  servers listen on — the pack's port plus its `port_offset`
- `MocklyContainer::http_base()` / `api_base()`
- `add_mock`, `delete_mock`, `reset`
- `activate_scenario`, `deactivate_scenario`
- `set_fault`, `clear_fault`

### Requirements

- Rust 1.85+
- Docker

See `clients/rust-testcontainers/README.md` for the full module reference.
