# Mockly — .NET Client

The .NET client starts, controls, and stops a Mockly process from your C# tests.

## Install

```sh
dotnet add package Mockly.Driver
```

The package bundles the native binary for your platform — no separate install step required.

## Quickstart

```csharp
using Mockly.Driver;
using Mockly.Driver.Models;

await using var server = await MocklyServer.CreateAsync();

await server.AddMockAsync(new Mock
{
    Id = "get-user",
    Request = new MockRequest { Method = "GET", Path = "/users/1" },
    Response = new MockResponse
    {
        Status = 200,
        Body = """{"id":1,"name":"Alice"}""",
        Headers = new() { ["Content-Type"] = "application/json" },
    },
});

// Point your service under test at server.HttpBase
// e.g. "http://127.0.0.1:45678"
```

## Factory methods

| Method | Description |
|---|---|
| `MocklyServer.CreateAsync(opts?)` | Starts the server. Installs the binary automatically via the bundled MSBuild targets. **Recommended for most cases.** |
| `MocklyServer.EnsureAsync(opts?)` | Like `CreateAsync`, but also calls `ResetAsync()` immediately — useful for test setup. |

Both implement `IAsyncDisposable` — use `await using` for automatic cleanup.

Both retry up to 3 times on ephemeral port conflicts.

## Configuration

```csharp
var server = await MocklyServer.CreateAsync(new MocklyServerOptions
{
    Scenarios =
    [
        new Scenario
        {
            Id = "payment-fail",
            Name = "Payment Failure",
            Patches =
            [
                new ScenarioPatch
                {
                    MockId = "charge",
                    Status = 503,
                    Body = """{"error":"unavailable"}""",
                },
            ],
        },
    ],
});
```

### Starting with mock packs

`Packs` declares [mock packs](../packs/using-packs.md) (the `ref` of a
`packs:` entry in `mockly.yaml`) to merge into the server at startup:

```csharp
await using var server = await MocklyServer.CreateAsync(new MocklyServerOptions
{
    Packs = ["mockly-registry.acme.internal/payments-team/payments-api:^2.3.0"],
    LockFile = "mockly.lock",          // the project's committed lock
    // UpdateLock = true,              // write a changed lock back to LockFile
    FrozenLockfile = Environment.GetEnvironmentVariable("CI") is not null,
    RegistryTokens = new Dictionary<string, string>
    {
        ["mockly-registry.acme.internal"] = Environment.GetEnvironmentVariable("ACME_REGISTRY_TOKEN")!,
    },
});
```

| Property | Description |
|---|---|
| `Packs` | Pack references, written to the generated config's `packs:` list. |
| `PackEntries` | Packs with [remaps](../packs/using-packs.md#remaps-path_prefix-and-port_offset) and [capabilities](../packs/using-packs.md#capabilities-allow), written after `Packs`: `new PackEntry(ref) { PortOffset = 100, PathPrefix = "/orders", Allow = [PackCapabilities.Webhooks] }` (`PortOffset` 0–65534; `Allow` from `PackCapabilities`). Checked with mockly's own rules (`PackEntry.Validate()`) before anything starts. |
| `LockFile` | The project's `mockly.lock`. Copied next to the generated config before start, so the versions it pins are used. Starting fails when it does not exist, unless `UpdateLock` is set (the write-back then creates it). |
| `UpdateLock` | After a successful start, write the lock Mockly ended up with back to `LockFile` if it changed. Off by default, so tests never rewrite a committed lock on their own; turn it on (or run `mockly fetch`) to pin new packs. |
| `FrozenLockfile` | `mockly start --frozen-lockfile`: fail unless the lock pins exactly the declared packs, and verify every pack against it. |
| `Offline` | `mockly start --offline`: take packs from the lock and the local cache only. |
| `DenyYanked` | `mockly start --deny-yanked`: fail instead of warning when a pack version in use was [yanked](../packs/using-packs.md#yanked-and-deprecated-packs). Needs the network: combined with offline, starting fails before mockly runs. |
| `StartupTimeout` | How long each start attempt waits for the management API (default 10 seconds; must be positive). |
| `RegistryTokens` | Registry host (`host[:port]`) → token, set as `MOCKLY_REGISTRY_TOKEN_<HOST>` on the mockly process only (`RegistryTokens.EnvVarName(host)` gives the name). |

A pack that needs a port of its own and may fire its webhooks:

```csharp
const string PackRef = "mockly-registry.acme.internal/orders-team/orders-api:^1.4.0";
await using var server = await MocklyServer.CreateAsync(new MocklyServerOptions
{
    PackEntries =
    [
        new PackEntry(PackRef)
        {
            PortOffset = 100, // the pack's HTTP port 8080 becomes 8180
            PathPrefix = "/orders",
            Allow = [PackCapabilities.Webhooks, PackCapabilities.LocalNetwork],
        },
    ],
});
var calls = await server.GetCallsAsync("create-order", PackEntry.PackId(PackRef));
```

`PackEntry.PackId(ref)` returns the `host/namespace/name` id the `pack`
overloads take, reading the reference as mockly does: a reference without a
host resolves against `MOCKLY_DEFAULT_REGISTRY_HOST`, else
`mockly-packs.dever.dk` (`PackEntry.PackId(ref, defaultHost)` names it
explicitly).

The pack cache is the usual one (`MOCKLY_CACHE_DIR`, or the user cache
directory), shared with the `mockly` CLI. A pack's mocks are served on the
ports the pack declares, plus its `PortOffset` — an HTTP pack on its own port is reachable at
`http://127.0.0.1:<that port>`, not at `server.HttpBase`.

## API reference

### Mocks

```csharp
using System.Collections.Generic;
using Mockly.Driver.Models;

// Add a mock
await server.AddMockAsync(new Mock(
    "get-orders",
    new MockRequest(
        "GET",
        "/orders",
        new Dictionary<string, string> { ["Authorization"] = "Bearer *" }),
    new MockResponse(
        200,
        """[{"id":1}]""",
        new Dictionary<string, string> { ["Content-Type"] = "application/json" },
        "100ms")));

// Inspect the currently registered mocks
var mocks = await server.ListMocksAsync();

// Replace a mock definition
var updated = await server.UpdateMockAsync("get-orders", new Mock(
    "get-orders",
    new MockRequest("GET", "/orders"),
    new MockResponse(
        200,
        """[{"id":1},{"id":2}]""",
        new Dictionary<string, string> { ["Content-Type"] = "application/json" })));

// Patch only the response fields you want to change
var patched = await server.PatchMockAsync(
    "get-orders",
    new MockResponsePatch(Status: 201, Body: "[]", Headers: new Dictionary<string, string>
    {
        ["X-Mock-Version"] = "v2",
    }, Delay: "250ms"));

// Remove a mock
await server.DeleteMockAsync("get-orders");
```

### Scenarios

```csharp
using System;
using System.Collections.Generic;
using System.Linq;
using Mockly.Driver.Models;

var createdScenario = await server.CreateScenarioAsync(new Scenario(
    "slow-checkout",
    "Slow checkout",
    new[]
    {
        new ScenarioPatch("charge", Status: 503, Delay: "750ms"),
    },
    "Used for retry-path tests"));

var scenarios = await server.ListScenariosAsync();
var loadedScenario = await server.GetScenarioAsync("slow-checkout");

var updatedScenario = await server.UpdateScenarioAsync(
    "slow-checkout",
    loadedScenario with { Name = "Slow checkout v2" });

// Activate a scenario before exercising your service
await server.ActivateScenarioAsync("slow-checkout");
var activeScenarios = await server.ListActiveScenariosAsync();
Console.WriteLine(string.Join(", ", activeScenarios.Active));

// Deactivate or delete it when you're done
await server.DeactivateScenarioAsync("slow-checkout");
await server.DeleteScenarioAsync("slow-checkout");
```

### Call verification

```csharp
using System;

var summary = await server.WaitForCallsAsync(
    "get-orders",
    count: 2,
    timeout: TimeSpan.FromSeconds(5));

if (summary.Count != 2)
{
    throw new InvalidOperationException($"Expected 2 calls, got {summary.Count}");
}

var latestCalls = await server.GetCallsAsync("get-orders");
Console.WriteLine(latestCalls.Calls[0].Path);

await server.ClearCallsAsync("get-orders");
await server.ClearAllCallsAsync();
```

### State

```csharp
using System.Collections.Generic;

var state = await server.GetStateAsync();
Console.WriteLine(state.GetValueOrDefault("order-status"));

var updatedState = await server.SetStateAsync(new Dictionary<string, string>
{
    ["order-status"] = "pending",
    ["retry-count"] = "1",
});
Console.WriteLine(updatedState["retry-count"]);

await server.DeleteStateAsync("retry-count");
```

#### Mocks from a pack

A mock from a [mock pack](../packs/using-packs.md) is addressed by its id together with the pack's `host/namespace/name` (without a version), which the client sends as the [management API](../reference/management-api.md#call-verification-http)'s `?pack=`. Leave the pack out and the call addresses the local config's mock, as before; log entries carry `matched_source`, the pack the matched mock came from.

```csharp
const string pack = "registry.example.com/acme/payments";
var summary = await server.GetCallsAsync("get-orders", pack);
await server.WaitForCallsAsync("get-orders", 1, TimeSpan.FromSeconds(5), pack);
await server.ClearCallsAsync("get-orders", pack);
var logs = await server.GetLogsAsync("get-orders", pack); // logs[0].MatchedSource
```

The pack overloads are part of `IMocklyServer` (`GetCallsAsync`, `ClearCallsAsync`, `WaitForCallsAsync`, `GetLogsAsync`, `GetLogsCountAsync`); `MocklyContainer` adds a `CancellationToken` to each. A `null` pack means the local mock.

#### Scenarios and state from a pack

`GetScenarioAsync`, `ActivateScenarioAsync` and `DeactivateScenarioAsync` have the same pack overloads — a pack's scenario is read-only, but it can be activated and deactivated — and so do `GetStateAsync`, `SetStateAsync` and `DeleteStateAsync`, which then address that pack's own state namespace (it shares nothing with the local state or another pack's). They are part of `IMocklyServer` too, and `MocklyContainer` again adds a `CancellationToken`:

```csharp
await server.ActivateScenarioAsync("payments-down", pack);
await server.SetStateAsync(new Dictionary<string, string> { ["balance"] = "0" }, pack);
var state = await server.GetStateAsync(pack);
await server.DeactivateScenarioAsync("payments-down", pack);
```

`MocklyPaths` exposes the matching `Scenario`, `ActivateScenario`, `DeactivateScenario`, `State` and `StateKey` paths.

### Logs

```csharp
using System.Linq;

var allLogs = await server.GetLogsAsync();
var matchedLogs = await server.GetLogsAsync("get-orders");

var totalLogs = await server.GetLogsCountAsync();
var matchedCount = await server.GetLogsCountAsync("get-orders");
Console.WriteLine($"{totalLogs} total / {matchedCount} matched");
Console.WriteLine(allLogs.FirstOrDefault()?.Path);
Console.WriteLine(matchedLogs.FirstOrDefault()?.MatchedId);

await server.ClearLogsAsync();
```

### Fault injection

```csharp
// Add latency and override status codes on all requests
await server.SetFaultAsync(new FaultConfig
{
    Enabled = true,
    Delay = "500ms",
    Status = 503,
    ErrorRate = 0.5f, // 50% of requests
});

// Remove the fault
await server.ClearFaultAsync();
```

### Reset and stop

```csharp
// Reset all dynamic mocks, active scenarios, and faults; keeps startup config
await server.ResetAsync();

// Explicit stop (or use IAsyncDisposable / await using)
await server.StopAsync();
```

## Integration with xUnit

```csharp
// SharedMocklyFixture.cs
using Mockly.Driver;

public sealed class MocklyFixture : IAsyncLifetime
{
    public MocklyServer Server { get; private set; } = null!;

    public async Task InitializeAsync()
        => Server = await MocklyServer.CreateAsync();

    public async Task DisposeAsync()
        => await Server.StopAsync();
}

// PaymentServiceTests.cs
public class PaymentServiceTests : IClassFixture<MocklyFixture>, IAsyncLifetime
{
    private readonly MocklyServer _server;

    public PaymentServiceTests(MocklyFixture fixture)
        => _server = fixture.Server;

    public Task InitializeAsync() => _server.ResetAsync(); // isolate each test

    public Task DisposeAsync() => Task.CompletedTask;

    [Fact]
    public async Task ReturnsUserFromMock()
    {
        await _server.AddMockAsync(new Mock
        {
            Id = "get-user",
            Request  = new MockRequest { Method = "GET", Path = "/users/1" },
            Response = new MockResponse { Status = 200, Body = """{"id":1}""" },
        });

        // ... call your service using _server.HttpBase, assert response ...
    }

    [Fact]
    public async Task Handles503ViaScenario()
    {
        await _server.AddMockAsync(new Mock
        {
            Id = "charge",
            Request  = new MockRequest { Method = "POST", Path = "/charge" },
            Response = new MockResponse { Status = 200, Body = """{"ok":true}""" },
        });

        await _server.ActivateScenarioAsync("payment-fail");

        // ... assert your service handles 503 gracefully ...
    }
}
```

## Integration with NUnit

```csharp
[TestFixture]
public class OrderServiceTests
{
    private MocklyServer _server = null!;

    [OneTimeSetUp]
    public async Task StartMockly()
        => _server = await MocklyServer.CreateAsync();

    [OneTimeTearDown]
    public async Task StopMockly()
        => await _server.StopAsync();

    [SetUp]
    public Task Reset() => _server.ResetAsync();

    [Test]
    public async Task ReturnsOrders()
    {
        await _server.AddMockAsync(/* ... */);
        // ...
    }
}
```

## Server properties

| Property | Description |
|---|---|
| `server.HttpBase` | Base URL of the mock HTTP server, e.g. `http://127.0.0.1:45123` |
| `server.ApiBase` | Base URL of the management API, e.g. `http://127.0.0.1:45124` |
| `server.HttpPort` | Numeric HTTP port |
| `server.ApiPort` | Numeric API port |

## Testcontainers

Mockly also ships a Docker-backed testcontainers module for .NET: `Testcontainers.Mockly`.

Use it instead of the driver when you want Docker-managed lifecycle, no local binary download, and the same container image in local tests and CI.

### Install

```sh
dotnet add package Testcontainers.Mockly
```

### Example

```csharp
using System.Net.Http;
using Mockly.Driver.Models;
using Testcontainers.Mockly;
using Xunit;

public class PaymentTests
{
    [Fact]
    public async Task ReturnsUserFromContainer()
    {
        await using var container = new MocklyBuilder().Build();
        await container.StartAsync();

        await container.AddMockAsync(new Mock(
            "get-user",
            new MockRequest("GET", "/users/1"),
            new MockResponse(200, """{"id":1}""")));

        using var http = new HttpClient();
        var body = await http.GetStringAsync($"{container.GetHttpBaseAddress()}/users/1");

        Assert.Equal("""{"id":1}""", body);
    }
}
```

### Key API

- `MocklyBuilder.WithInlineConfig(yaml)` to replace the container config
- Mock packs: `WithPacks(refs...)` (appended to the config as `packs:`),
  `WithPackEntries(entries...)` (`PackEntry` with `PortOffset`, `PathPrefix`
  and `Allow`), `MocklyBuilder.PackId(ref)` (the id the `pack` overloads take;
  a host-less ref resolves against `mockly-packs.dever.dk`, since the container
  does not see your `MOCKLY_DEFAULT_REGISTRY_HOST`),
  `WithLockFile(path)` (copied to `/config/mockly.lock`), `WithFrozenLockfile()`,
  `WithOffline()`, `WithDenyYanked()`, `WithRegistryToken(host, token)` (container environment),
  `WithCacheDir(path)` (bind-mounted as `MOCKLY_CACHE_DIR`; writable by UID
  65532 for downloads and `--frozen-lockfile`). `WithOptions` applies the same
  `MocklyServerOptions` pack properties, with `StartupTimeout` as the readiness wait's timeout; it rejects
  `UpdateLock`, since the lock Mockly writes stays in the container (run `mockly fetch` instead).
  Publish the ports a pack's own servers listen on — the pack's port plus its
  `PortOffset` — with `WithPortBinding(port, true)`
- `MocklyContainer.GetHttpBaseAddress()` / `GetApiBaseAddress()` for base URLs
- `AddMockAsync`, `DeleteMockAsync`, `ResetAsync`
- `ActivateScenarioAsync`, `DeactivateScenarioAsync`
- `SetFaultAsync`, `ClearFaultAsync`

### Requirements

- .NET 8+
- Docker

See `clients/dotnet/src/Testcontainers.Mockly/README.md` for the full module reference.
