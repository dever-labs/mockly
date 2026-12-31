# Mockly — Go Client

The Go client starts, controls, and stops a Mockly process from within your Go tests.

## Install

```sh
go get github.com/dever-labs/mockly/clients/go
```

## Quickstart

```go
package mypackage_test

import (
    "testing"

    mocklydriver "github.com/dever-labs/mockly/clients/go"
)

func TestMyService(t *testing.T) {
    // Install binary if needed, then start the server
    server, err := mocklydriver.Ensure(
        mocklydriver.Options{},
        mocklydriver.InstallOptions{},
    )
    if err != nil {
        t.Fatalf("start mockly: %v", err)
    }
    defer server.Stop()

    err = server.AddMock(mocklydriver.Mock{
        ID: "get-user",
        Request: mocklydriver.Request{Method: "GET", Path: "/users/1"},
        Response: mocklydriver.Response{
            Status: 200,
            Body:   `{"id":1,"name":"Alice"}`,
            Headers: map[string]string{"Content-Type": "application/json"},
        },
    })
    if err != nil {
        t.Fatalf("add mock: %v", err)
    }

    // Point your service under test at server.HTTPBase, then assert responses
    _ = server.HTTPBase // e.g. "http://127.0.0.1:45678"
}
```

## Factory methods

| Function | Description |
|---|---|
| `mocklydriver.Ensure(opts, installOpts)` | Downloads the binary if not present, then starts the server. **Recommended for most cases.** |
| `mocklydriver.Create(opts)` | Starts the server using an already-installed binary. Fails immediately if the binary cannot be found. |

Both retry up to 3 times on ephemeral port conflicts.

## Configuration

```go
// With pre-loaded scenarios
server, err := mocklydriver.Ensure(
    mocklydriver.Options{
        Scenarios: []mocklydriver.Scenario{
            {
                ID:   "payment-fail",
                Name: "Payment Failure",
                Patches: []mocklydriver.ScenarioPatch{
                    {MockID: "charge", Status: ptr(503), Body: ptr(`{"error":"unavailable"}`)},
                },
            },
        },
    },
    mocklydriver.InstallOptions{},
)
```

### Starting with mock packs

`Packs` declares [mock packs](../packs/using-packs.md) (the `ref` of a
`packs:` entry in `mockly.yaml`) to merge into the server at startup:

```go
server, err := mocklydriver.Create(mocklydriver.Options{
    Packs:    []string{"mockly-registry.acme.internal/payments-team/payments-api:^2.3.0"},
    LockFile: "testdata/mockly.lock", // the project's committed lock
    // UpdateLock: true,              // write a changed lock back to LockFile
    FrozenLockfile: os.Getenv("CI") != "",
    RegistryTokens: map[string]string{
        "mockly-registry.acme.internal": os.Getenv("ACME_REGISTRY_TOKEN"),
    },
})
```

| Field | Description |
|---|---|
| `Packs []string` | Pack references, written to the generated config's `packs:` list. |
| `PackEntries []PackEntry` | Packs with [remaps](../packs/using-packs.md#remaps-path_prefix-and-port_offset) and [capabilities](../packs/using-packs.md#capabilities-allow), written after `Packs`: `Ref`, `PortOffset` (0–65534), `PathPrefix` (`/orders`, `/api/v2`) and `Allow` (`AllowWebhooks`, `AllowSNMPTraps`, `AllowLocalNetwork`, `AllowGlobalFaults`). `Create` checks them with mockly's own rules (`PackEntry.Validate`) before anything starts. |
| `LockFile string` | The project's `mockly.lock`. Copied next to the generated config before start, so the versions it pins are used. Starting fails when it does not exist, unless `UpdateLock` is set (the write-back then creates it). |
| `UpdateLock bool` | After a successful start, write the lock Mockly ended up with back to `LockFile` if it changed. Off by default, so tests never rewrite a committed lock on their own; turn it on (or run `mockly fetch`) to pin new packs. |
| `FrozenLockfile bool` | `mockly start --frozen-lockfile`: fail unless the lock pins exactly the declared packs, and verify every pack against it. |
| `Offline bool` | `mockly start --offline`: take packs from the lock and the local cache only. |
| `DenyYanked bool` | `mockly start --deny-yanked`: fail instead of warning when a pack version in use was [yanked](../packs/using-packs.md#yanked-and-deprecated-packs). Needs the network: combined with offline, starting fails before mockly runs. |
| `StartupTimeout time.Duration` | How long each start attempt waits for the management API (zero, the zero value: 15s; negative is an error). |
| `RegistryTokens RegistryTokens` | Registry host (`host[:port]`) → token (a `map[string]string`), set as `MOCKLY_REGISTRY_TOKEN_<HOST>` on the mockly process only (`mocklydriver.RegistryTokenEnvVar(host)` gives the name). Printing it with `fmt`, `encoding/json` or `log/slog` shows the hosts, not the tokens. Two hosts that are the same registry are an error (`RegistryTokenEnvVars` does the mapping and the check). |

A pack that needs a port of its own and may fire its webhooks:

```go
const ref = "mockly-registry.acme.internal/orders-team/orders-api:^1.4.0"
server, err := mocklydriver.Create(mocklydriver.Options{
    PackEntries: []mocklydriver.PackEntry{{
        Ref:        ref,
        PortOffset: 100,    // the pack's HTTP port 8080 becomes 8180
        PathPrefix: "/orders",
        Allow:      []string{mocklydriver.AllowWebhooks, mocklydriver.AllowLocalNetwork},
    }},
})
// http://127.0.0.1:8180/orders/... now answers with the pack's mocks.
pack, err := mocklydriver.PackID(ref) // "mockly-registry.acme.internal/orders-team/orders-api"
calls, err := server.GetCalls("create-order", mocklydriver.InPack(pack))
```

`PackID(ref)` gives the `host/namespace/name` id that `InPack` takes, reading
the reference as mockly does: a reference without a host resolves against
`MOCKLY_DEFAULT_REGISTRY_HOST`, else `mockly-packs.dever.dk`
(`PackIDWithDefaultHost` takes the host explicitly).

The pack cache is the usual one (`MOCKLY_CACHE_DIR`, or the user cache
directory), shared with the `mockly` CLI. A pack's mocks are served on the
ports the pack declares, plus its `PortOffset` — an HTTP pack on its own port is reachable at
`http://127.0.0.1:<that port>`, not at `server.HTTPBase`. Address a pack's
mocks, scenarios and state with `mocklydriver.InPack(...)`.

## API reference

### Mocks

```go
statusCreated := 201
emptyBody := `[]`
retryDelay := "250ms"

// Add a mock
err = server.AddMock(mocklydriver.Mock{
    ID: "get-orders",
    Request: mocklydriver.MockRequest{
        Method:  "GET",
        Path:    "/orders",
        Headers: map[string]string{"Authorization": "Bearer *"},
    },
    Response: mocklydriver.MockResponse{
        Status:  200,
        Body:    `[{"id":1}]`,
        Headers: map[string]string{"Content-Type": "application/json"},
        Delay:   "100ms",
    },
})

// Inspect the currently registered mocks
mocks, err := server.ListMocks()
if err != nil {
    t.Fatalf("list mocks: %v", err)
}
_ = mocks

// Replace a mock definition
updated, err := server.UpdateMock("get-orders", mocklydriver.Mock{
    ID: "get-orders",
    Request: mocklydriver.MockRequest{Method: "GET", Path: "/orders"},
    Response: mocklydriver.MockResponse{
        Status:  200,
        Body:    `[{"id":1},{"id":2}]`,
        Headers: map[string]string{"Content-Type": "application/json"},
    },
})
if err != nil {
    t.Fatalf("update mock: %v", err)
}
_ = updated

// Patch only the response fields you want to change
patched, err := server.PatchMock("get-orders", mocklydriver.MockResponsePatch{
    Status: &statusCreated,
    Body:   &emptyBody,
    Headers: map[string]string{
        "X-Mock-Version": "v2",
    },
    Delay: &retryDelay,
})
if err != nil {
    t.Fatalf("patch mock: %v", err)
}
_ = patched

// Remove a mock
err = server.DeleteMock("get-orders")
```

### Scenarios

```go
scenarioStatus := 503
scenarioDelay := "750ms"

createdScenario, err := server.CreateScenario(mocklydriver.Scenario{
    ID:          "slow-checkout",
    Name:        "Slow checkout",
    Description: "Used for retry-path tests",
    Patches: []mocklydriver.ScenarioPatch{
        {
            MockID: "charge",
            Status: &scenarioStatus,
            Delay:  &scenarioDelay,
        },
    },
})
if err != nil {
    t.Fatalf("create scenario: %v", err)
}
_ = createdScenario

scenarios, err := server.ListScenarios()
if err != nil {
    t.Fatalf("list scenarios: %v", err)
}
_ = scenarios

loadedScenario, err := server.GetScenario("slow-checkout")
if err != nil {
    t.Fatalf("get scenario: %v", err)
}

loadedScenario.Name = "Slow checkout v2"
updatedScenario, err := server.UpdateScenario("slow-checkout", *loadedScenario)
if err != nil {
    t.Fatalf("update scenario: %v", err)
}
_ = updatedScenario

// Activate a scenario before exercising your service
err = server.ActivateScenario("slow-checkout")
if err != nil {
    t.Fatalf("activate scenario: %v", err)
}

activeScenarios, err := server.ListActiveScenarios()
if err != nil {
    t.Fatalf("list active scenarios: %v", err)
}
_ = activeScenarios.Active

// Deactivate or delete it when you're done
err = server.DeactivateScenario("slow-checkout")
if err != nil {
    t.Fatalf("deactivate scenario: %v", err)
}
err = server.DeleteScenario("slow-checkout")
```

### Call verification

```go
summary, err := server.WaitForCalls("get-orders", 2, 5)
if err != nil {
    t.Fatalf("wait for calls: %v", err)
}
if summary.Count != 2 {
    t.Fatalf("expected 2 calls, got %d", summary.Count)
}

latestCalls, err := server.GetCalls("get-orders")
if err != nil {
    t.Fatalf("get calls: %v", err)
}
_ = latestCalls.Calls

err = server.ClearCalls("get-orders")
if err != nil {
    t.Fatalf("clear calls: %v", err)
}
err = server.ClearAllCalls()
```

### State

```go
state, err := server.GetState()
if err != nil {
    t.Fatalf("get state: %v", err)
}
_ = state["order-status"]

updatedState, err := server.SetState(map[string]string{
    "order-status": "pending",
    "retry-count":  "1",
})
if err != nil {
    t.Fatalf("set state: %v", err)
}
_ = updatedState["retry-count"]

err = server.DeleteState("retry-count")
```

#### Mocks from a pack

A mock from a [mock pack](../packs/using-packs.md) is addressed by its id together with the pack's `host/namespace/name` (without a version), which the client sends as the [management API](../reference/management-api.md#call-verification-http)'s `?pack=`. Leave the pack out and the call addresses the local config's mock, as before; log entries carry `matched_source`, the pack the matched mock came from.

```go
const pack = "registry.example.com/acme/payments"
calls, err := server.GetCalls("get-orders", mocklydriver.InPack(pack))
_, err = server.WaitForCalls("get-orders", 1, 5*time.Second, mocklydriver.InPack(pack))
err = server.ClearCalls("get-orders", mocklydriver.InPack(pack))
logs, err := server.GetLogs("get-orders", mocklydriver.InPack(pack)) // logs[0].MatchedSource == pack
// The Testcontainers module takes the same option: c.GetCalls(ctx, "get-orders", testcontainersmockly.InPack(pack))
```

`InPack` works with `GetCalls`, `ClearCalls`, `WaitForCalls`, `GetLogs` and `GetLogsCount`.

#### Scenarios and state from a pack

`InPack` also works with `GetScenario`, `ActivateScenario` and `DeactivateScenario` — a pack's scenario is read-only, but it can be activated and deactivated — and with `GetState`, `SetState` and `DeleteState`, which then address that pack's own state namespace (it shares nothing with the local state or another pack's):

```go
err = server.ActivateScenario("payments-down", mocklydriver.InPack(pack))
_, err = server.SetState(map[string]string{"balance": "0"}, mocklydriver.InPack(pack))
state, err := server.GetState(mocklydriver.InPack(pack))
err = server.DeactivateScenario("payments-down", mocklydriver.InPack(pack))
```

### Logs

```go
allLogs, err := server.GetLogs("")
if err != nil {
    t.Fatalf("get logs: %v", err)
}
matchedLogs, err := server.GetLogs("get-orders")
if err != nil {
    t.Fatalf("get filtered logs: %v", err)
}
_ = allLogs
_ = matchedLogs

totalLogs, err := server.GetLogsCount("")
if err != nil {
    t.Fatalf("count logs: %v", err)
}
matchedCount, err := server.GetLogsCount("get-orders")
if err != nil {
    t.Fatalf("count filtered logs: %v", err)
}
_ = totalLogs
_ = matchedCount

err = server.ClearLogs()
```

### Fault injection

```go
// Add latency and override status codes on all requests
server.SetFault(mocklydriver.FaultConfig{
    Enabled:        true,
    Delay:          "500ms",
    Status: 503,
    ErrorRate:      0.5, // 50% of requests
})

// Remove the fault
server.ClearFault()
```

### Reset and stop

```go
// Reset all dynamic mocks, active scenarios, and faults; keeps startup config
server.Reset()

// Kill the process
server.Stop()
```

## Integration with `testing.T`

### TestMain (shared server for a package)

```go
package mypackage_test

import (
    "os"
    "testing"

    mocklydriver "github.com/dever-labs/mockly/clients/go"
)

var mockly *mocklydriver.Server

func TestMain(m *testing.M) {
    var err error
    mockly, err = mocklydriver.Ensure(mocklydriver.Options{}, mocklydriver.InstallOptions{})
    if err != nil {
        panic(err)
    }
    code := m.Run()
    mockly.Stop()
    os.Exit(code)
}

func TestGetUser(t *testing.T) {
    defer mockly.Reset()

    mockly.AddMock(mocklydriver.Mock{
        ID:       "get-user",
        Request:  mocklydriver.Request{Method: "GET", Path: "/users/1"},
        Response: mocklydriver.Response{Status: 200, Body: `{"id":1}`},
    })

    // ... test your service ...
}
```

### Per-test server

```go
func TestIsolated(t *testing.T) {
    server, err := mocklydriver.Ensure(mocklydriver.Options{}, mocklydriver.InstallOptions{})
    if err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() { server.Stop() })

    // ... test ...
}
```

## Server properties

| Field | Description |
|---|---|
| `server.HTTPBase` | Base URL of the mock HTTP server, e.g. `http://127.0.0.1:45123` |
| `server.APIBase` | Base URL of the management API, e.g. `http://127.0.0.1:45124` |
| `server.HTTPPort` | Numeric HTTP port |
| `server.APIPort` | Numeric API port |

## Testcontainers

Mockly also ships a Docker-backed Go testcontainers module in the same repository: `github.com/dever-labs/mockly/clients/go/testcontainers`.

Use it instead of the driver when you want Docker-managed lifecycle, no local binary download, and the same container image in local tests and CI.

### Install

```sh
go get github.com/dever-labs/mockly/clients/go/testcontainers
go get github.com/testcontainers/testcontainers-go
```

### Example

```go
package mypackage_test

import (
    "context"
    "io"
    "net/http"
    "testing"

    mocklydriver "github.com/dever-labs/mockly/clients/go"
    testcontainersmockly "github.com/dever-labs/mockly/clients/go/testcontainers"
)

func TestReturnsUserFromContainer(t *testing.T) {
    ctx := context.Background()
    container, err := testcontainersmockly.Run(ctx)
    if err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() { _ = container.Terminate(context.Background()) })

    if err := container.AddMock(ctx, mocklydriver.Mock{
        ID: "get-user",
        Request: mocklydriver.MockRequest{Method: http.MethodGet, Path: "/users/1"},
        Response: mocklydriver.MockResponse{Status: 200, Body: `{"id":1}`},
    }); err != nil {
        t.Fatal(err)
    }

    httpBase, _ := container.HTTPBase(ctx)
    resp, err := http.Get(httpBase + "/users/1")
    if err != nil {
        t.Fatal(err)
    }
    defer resp.Body.Close()
    body, _ := io.ReadAll(resp.Body)

    if got := string(body); resp.StatusCode != 200 || got != `{"id":1}` {
        t.Fatalf("unexpected response: status=%d body=%s", resp.StatusCode, got)
    }
}
```

### Key API

- `Run(ctx, opts...)` to start the container
- `WithImage(image)` and `WithInlineConfig(yaml)` startup options
- Mock packs: `WithPacks(refs...)` (appended to the config as `packs:`),
  `WithPackEntries(entries...)` (packs with `PortOffset`, `PathPrefix` and
  `Allow`; see `mocklydriver.PackEntry`), `PackID(ref)` (the id `InPack`
  takes; a host-less ref resolves against `mockly-packs.dever.dk`, since the
  container does not see your `MOCKLY_DEFAULT_REGISTRY_HOST`),
  `WithLockFile(hostPath)` (copied to `/config/mockly.lock`),
  `WithFrozenLockfile()`, `WithOffline()`, `WithDenyYanked()`, `WithRegistryTokens(map)` (container
  environment), `WithCacheDir(hostDir)` (bind-mounted as `MOCKLY_CACHE_DIR`;
  must be writable by UID 65532 for downloads and `--frozen-lockfile`) and
  `WithExposedPorts(ports...)` for ports a pack's own servers listen on —
  the pack's port plus its `PortOffset`, e.g. `WithExposedPorts("8180/tcp")`
  for a pack on 8080 with `PortOffset: 100`
- `HTTPBase(ctx)` / `APIBase(ctx)`
- `AddMock`, `DeleteMock`, `Reset`
- `ActivateScenario`, `DeactivateScenario`
- `SetFault`, `ClearFault`

### Requirements

- Go 1.21+
- Docker
