# Client Libraries

Mockly ships official clients for both native-process and Docker-backed test setups, so you can choose between a locally managed binary or a containerized Mockly instance.

| Language | Driver package | Testcontainers package | Install |
|---|---|---|---|
| **Go** | `github.com/dever-labs/mockly/clients/go` | `github.com/dever-labs/mockly/clients/go/testcontainers` | `go get github.com/dever-labs/mockly/clients/go` or `go get github.com/dever-labs/mockly/clients/go/testcontainers` |
| **Node.js / TypeScript** | `@dever-labs/mockly-driver` | `@dever-labs/mockly-testcontainers` | `npm i -D @dever-labs/mockly-driver` or `npm i -D @dever-labs/mockly-testcontainers testcontainers` |
| **Java** | `io.github.dever-labs:mockly-driver` | `io.github.dever-labs:mockly-testcontainers` | See Maven/Gradle below |
| **Kotlin** | `io.github.dever-labs:mockly-driver-kotlin` | _(use `mockly-testcontainers`, the Java module, directly)_ | See Maven/Gradle below |
| **.NET / C#** | `Mockly.Driver` | `Testcontainers.Mockly` | `dotnet add package Mockly.Driver` or `dotnet add package Testcontainers.Mockly` |
| **Python** | `mockly-driver` | `mockly-testcontainers` | `pip install mockly-driver` or `pip install mockly-testcontainers` |
| **PHP** | `dever-labs/mockly-driver` | `dever-labs/mockly-testcontainers` | `composer require --dev dever-labs/mockly-driver` or `composer require --dev dever-labs/mockly-testcontainers` |
| **Rust** | `mockly-driver` | `mockly-testcontainers` | `mockly-driver = "0.15.0"` <!-- x-release-please-version --> or `mockly-testcontainers = "0.13.1"` <!-- x-release-please-version --> in `[dev-dependencies]` |
| **Elixir** | — | `mockly_testcontainers` (a spike, not published to Hex) | See [Elixir](elixir.md) |

Driver clients:
- Automatically find or install the Mockly binary for the current platform
- Allocate two free ports atomically (no TOCTOU races)
- Retry startup up to 3 times on port conflicts

Testcontainers modules:
- Start `ghcr.io/dever-labs/mockly:latest` in Docker using each language's Testcontainers library
- Require no binary download on the host machine
- Expose the same core concepts: `addMock`, `activateScenario`, `setFault`, `reset`, `stop` / cleanup

> **Mock packs.** The call, wait, clear-calls and log helpers of every
> driver and Testcontainers module take an optional pack, sent as the
> management API's `?pack=<host/namespace/name>`, to address a mock from a
> [mock pack](../packs/using-packs.md); each log entry carries
> `matched_source`. So do the get, activate and deactivate scenario helpers
> (a pack's scenario is read-only, but it can be switched on and off) and
> the get, set and delete state helpers, which then address that pack's own
> state namespace. Left out, every helper addresses the local config, as
> before. Each client's page shows its idiom (an option, a keyword argument,
> an overload or an `*_in_pack` method).

## Starting with mock packs

Every driver and Testcontainers module can start Mockly with
[mock packs](../packs/using-packs.md) merged in, using the same options
(spelled the language's way):

| Option | Driver | Testcontainers |
|---|---|---|
| `packs` | Pack references (the `ref` of a `packs:` entry), written to the generated config. | Appended to the config — the default one or an inline one — as a top-level `packs:` block. An inline config with a `packs:` block of its own is an error: list every pack in one place. |
| pack entries | A pack with `portOffset`, `pathPrefix` and `allow` (see below), written as a structured `packs:` entry. | The same, appended like `packs`. |
| `lockFile` | The project's `mockly.lock`, copied next to the generated config before start so its pins are used. Starting fails when it does not exist, unless `updateLock` is set (the write-back then creates it). | Copied to `/config/mockly.lock`; starting fails when it does not exist. |
| `updateLock` | Write the lock Mockly ended up with back to `lockFile`, only if it changed; it needs a `lockFile`. **Off by default**: a test run never rewrites a committed lock on its own. | — (the lock Mockly writes stays in the container; run `mockly fetch`) |
| `frozenLockfile`, `offline`, `denyYanked` | `mockly start --frozen-lockfile` / `--offline` / `--deny-yanked`. | The same flags on the container's command. |
| `registryTokens` | Registry host → token, set as `MOCKLY_REGISTRY_TOKEN_<HOST>` on the mockly process only. Each client exports the name encoding (`registryTokenEnvVar` and friends). | Set in the container's environment. |
| `cacheDir` | — (the usual `MOCKLY_CACHE_DIR` / user cache, shared with the CLI) | A host directory bind-mounted as the pack cache (`MOCKLY_CACHE_DIR=/cache`); the container's UID 65532 must be able to write to it for downloads and `--frozen-lockfile`. |
| exposed ports | — | Expose the ports a pack's own servers listen on: the pack's port plus its `portOffset`. |
| `startupTimeout` | How long a start attempt waits for the management API. It must be positive (zero or less is an error, except Go's zero value, which means the default). A start that times out fails; only port conflicts are retried. | — (each module's own readiness wait; .NET's `WithOptions` takes `StartupTimeout`) |

The startup timeout defaults differ per driver:

| Driver | Default startup timeout |
|---|---|
| Go | 15 s (`DefaultStartupTimeout`) |
| Rust | 5 s |
| Node.js, Java, Kotlin, .NET, Python, PHP | 10 s |

Drivers write the generated config to a temporary directory of their own,
since `mockly start` reads and writes `mockly.lock` next to the config. A
pack's mocks are served on the ports the pack declares: a pack whose HTTP
mocks use another port than the driver's HTTP server gets a listener of its
own there (see [Shared and one-source protocols](../packs/using-packs.md#shared-and-one-source-protocols)).

For CI, commit `mockly.lock`, pass it as `lockFile` with `frozenLockfile`,
and add `offline` against a restored cache when the job must not reach the
registry. Run `mockly fetch` (or set `updateLock` once) to pin new packs.
Go takes the options as `Options` fields, Rust as a `PackOptions` passed to
`create_with_packs` / `ensure_with_packs`, and the Elixir Testcontainers
module as `with_packs/2` and friends — see each client's page.

### Pack entries and pack ids

Besides a plain reference, every client takes a pack **entry** with the
[remaps](../packs/using-packs.md#remaps-path_prefix-and-port_offset) and
[capabilities](../packs/using-packs.md#capabilities-allow) of a `packs:`
entry in `mockly.yaml`:

| Field | Meaning |
|---|---|
| `ref` | The pack reference. |
| `portOffset` | Added to every port the pack binds, 0–65534. |
| `pathPrefix` | Confines the pack's paths to a prefix such as `/orders` or `/api/v2`. |
| `allow` | Capabilities: `webhooks`, `snmp-traps`, `local-network` (only with one of the first two), `global-faults`. |

The clients check an entry with mockly's own rules (the offset range, the
prefix grammar, the capability names) before anything starts, and quote
every value they write. Each client spells it its own way:

| Client | Pack entry | Pack id |
|---|---|---|
| Go | `Options.PackEntries: []PackEntry{{Ref, PortOffset, PathPrefix, Allow}}`; Testcontainers `WithPackEntries(...)` | `PackID(ref)` |
| Node.js | an item of `packs`: `{ ref, portOffset, pathPrefix, allow }` | `packId(ref)` |
| Python | an item of `packs`: `PackEntry(ref, port_offset=, path_prefix=, allow=)` | `pack_id(ref)` |
| Java | `pack(PackEntry.of(ref).withPortOffset(..).withPathPrefix(..).withAllow(..))`; Testcontainers `withPackEntries(...)` | `PackEntry.packId(ref)`; Testcontainers `MocklyContainer.packId(ref)` |
| Kotlin | `pack(ref) { portOffset = ..; pathPrefix = ..; allow(..) }` | `packId(ref)` |
| .NET | `PackEntries = [new PackEntry(ref) { PortOffset, PathPrefix, Allow }]`; Testcontainers `WithPackEntries(...)` | `PackEntry.PackId(ref)`; Testcontainers `MocklyBuilder.PackId(ref)` |
| Rust | `PackOptions.pack_entries: vec![PackEntry::new(ref).port_offset(..).path_prefix(..).allow([..])]`; Testcontainers `with_pack_entry(...)` | `pack_id(ref)` |
| PHP | an item of `packs`: `new PackEntry($ref, portOffset:, pathPrefix:, allow:)`; Testcontainers `withPackEntries(...)` | `PackEntry::packId($ref)` |
| Elixir | `with_pack(config, ref, port_offset:, path_prefix:, allow:)` or a keyword list in `with_packs/2` | `pack_id(ref)` |

The **pack id** helper turns a reference such as `acme/api:^1.0.0` or
`registry.example.com/acme/api:1.2.0` into the `host/namespace/name`
(`mockly-packs.dever.dk/acme/api`, `registry.example.com/acme/api`) that the
`pack` option of the helpers above takes, reading it exactly as mockly does:
a first segment is the registry only if it contains a `.` or `:` or is
`localhost`, and the tag is dropped. A reference without a host resolves
against `MOCKLY_DEFAULT_REGISTRY_HOST`, else `mockly-packs.dever.dk`, in the
drivers (the mockly they start sees the same environment); the
Testcontainers modules use `mockly-packs.dever.dk`, since the container does
not see your environment — each takes the default host as an argument too.

```ts
const ref = 'registry.example.com/acme/hooks:^1.0.0'
const server = await MocklyServer.create({
  packs: [{ ref, portOffset: 100, allow: ['webhooks'] }], // the pack's 8080 is served on 8180
})
await server.waitForCalls('hook', 1, '5s', { pack: packId(ref) })
```

### Limitations

- **A pack's ports are fixed for a run.** A pack's servers bind the ports
  the pack declares, plus its `portOffset`, so parallel tests that start the
  same pack with the same offset, or a port that is already in use,
  collide. Give each parallel run its own `portOffset`, or use a
  Testcontainers module (each container has its own ports).
- **Minimum Mockly version.** `offline` and `denyYanked` need a Mockly that
  has `mockly start --offline` / `--deny-yanked`: the release after
  v0.18.0. The drivers download their own default version (v0.18.0 today,
  moved up with each release), so until that release set the version (or
  `MOCKLY_VERSION`) to a newer one to use them. The
  Testcontainers modules run `ghcr.io/dever-labs/mockly:latest` by default.
- **The Testcontainers cache dir must be writable by UID 65532**, the user
  the image runs as, for downloads and `--frozen-lockfile`:

  ```sh
  mkdir -p .mockly-cache && sudo chown 65532:65532 .mockly-cache
  ```

## Go

```go
import mocklydriver "github.com/dever-labs/mockly/clients/go"

server, err := mocklydriver.Ensure(mocklydriver.Options{}, mocklydriver.InstallOptions{})
defer server.Stop()

server.AddMock(mocklydriver.Mock{
    ID:       "get-user",
    Request:  mocklydriver.Request{Method: "GET", Path: "/users/1"},
    Response: mocklydriver.Response{Status: 200, Body: `{"id":1}`},
})
// server.HTTPBase = "http://127.0.0.1:<port>"
```

[→ Full Go docs](go.md)

## Node.js / TypeScript

```ts
import { MocklyServer } from '@dever-labs/mockly-driver'

const server = await MocklyServer.ensure()
await server.addMock({
    id: 'get-user',
    request: { method: 'GET', path: '/users/1' },
    response: { status: 200, body: '{"id":1}' },
})
// server.httpBase = "http://127.0.0.1:<port>"
await server.stop()
```

[→ Full Node.js docs](node.md)

## Java

```xml
<dependency>
  <groupId>io.github.dever-labs</groupId>
  <artifactId>mockly-driver</artifactId>
  <version>0.15.0</version> <!-- x-release-please-version -->
  <scope>test</scope>
</dependency>
```

```java
try (MocklyServer server = MocklyServer.ensure(MocklyConfig.builder().build())) {
    server.addMock(Mock.builder("get-user",
        MockRequest.builder("GET", "/users/1").build(),
        MockResponse.builder(200).body("{\"id\":1}").build()
    ).build());
    // server.httpBase = "http://127.0.0.1:<port>"
}
```

[→ Full Java docs](java.md)

## Kotlin

```xml
<dependency>
  <groupId>io.github.dever-labs</groupId>
  <artifactId>mockly-driver-kotlin</artifactId>
  <version>0.15.0</version> <!-- x-release-please-version -->
  <scope>test</scope>
</dependency>
```

```kotlin
import io.mockly.driver.kotlin.*

val server = mocklyServer { httpPort = 0 }
server.addMock(mock("get-user") {
    request("GET", "/users/1")
    response(200) { body = """{"id":1}""" }
})
// server.httpBase = "http://127.0.0.1:<port>"
server.stop()
```

A thin, idiomatic Kotlin DSL wrapper over the Java client — same binary, same HTTP protocol, no duplicated logic.

[→ Full Kotlin docs](kotlin.md)

## .NET / C#

```sh
dotnet add package Mockly.Driver
```

```csharp
await using var server = await MocklyServer.CreateAsync();
await server.AddMockAsync(new Mock {
    Id = "get-user",
    Request  = new MockRequest { Method = "GET", Path = "/users/1" },
    Response = new MockResponse { Status = 200, Body = """{"id":1}""" },
});
// server.HttpBase = "http://127.0.0.1:<port>"
```

[→ Full .NET docs](dotnet.md)

## Python

```sh
pip install mockly-driver
```

```python
from mockly_driver import MocklyServer, Mock, MockRequest, MockResponse

server = MocklyServer.ensure()
server.add_mock(Mock(
    id="get-user",
    request=MockRequest(method="GET", path="/users/1"),
    response=MockResponse(status=200, body='{"id":1}'),
))
# server.http_base = "http://127.0.0.1:<port>"
server.stop()
```

[→ Full Python docs](python.md)

## PHP

```sh
composer require --dev dever-labs/mockly-driver
```

```php
use Mockly\Driver\MocklyServer;
use Mockly\Driver\Model\{Mock, MockRequest, MockResponse};

$server = MocklyServer::ensure();
$server->addMock(new Mock(
    id: 'get-user',
    request: new MockRequest(method: 'GET', path: '/users/1'),
    response: new MockResponse(status: 200, body: '{"id":1}'),
));
// $server->httpBase = "http://127.0.0.1:<port>"
$server->stop();
```

[→ Full PHP docs](php.md)

## Rust

```toml
[dev-dependencies]
mockly-driver = "0.15.0" # x-release-please-version
```

```rust
let mut server = MocklyServer::ensure(ServerOptions::default(), Default::default()).unwrap();
server.add_mock(&Mock {
    id: "get-user".into(),
    request: Request { method: "GET".into(), path: "/users/1".into(), ..Default::default() },
    response: Response { status: 200, body: Some(r#"{"id":1}"#.into()), ..Default::default() },
}).unwrap();
// server.http_base = "http://127.0.0.1:<port>"
```

[→ Full Rust docs](rust.md)

## Testcontainers

Every supported language also has Docker-backed Testcontainers support. These modules run `ghcr.io/dever-labs/mockly:latest`, avoid a host binary download, and keep the same Mockly control surface for mocks, scenarios, reset, and fault injection.

### Go

```go
ctx := context.Background()
container, _ := testcontainersmockly.Run(ctx)
defer container.Terminate(ctx)
container.AddMock(ctx, mocklydriver.Mock{
    ID: "ping",
    Request: mocklydriver.MockRequest{Method: http.MethodGet, Path: "/ping"},
    Response: mocklydriver.MockResponse{Status: 200, Body: `{"ok":true}`},
})
httpBase, _ := container.HTTPBase(ctx)
resp, _ := http.Get(httpBase + "/ping")
```

### Node.js / TypeScript

```ts
const container = await new MocklyContainerBuilder().start()
try {
  await container.addMock({
    id: 'ping',
    request: { method: 'GET', path: '/ping' },
    response: { status: 200, body: '{"ok":true}' },
  })
  const response = await fetch(`${container.getHttpBase()}/ping`)
} finally {
  await container.stop()
}
```

### Java

```java
MocklyContainer container = new MocklyContainer();
container.start();
try {
    container.addMock(Mock.builder(
            "ping",
            MockRequest.builder("GET", "/ping").build(),
            MockResponse.builder(200).body("{\"ok\":true}").build()
    ).build());
    HttpResponse<String> response = HttpClient.newHttpClient().send(
            HttpRequest.newBuilder(URI.create(container.getHttpBase() + "/ping")).GET().build(),
            HttpResponse.BodyHandlers.ofString());
} finally {
    container.stop();
}
```

### .NET / C#

```csharp
await using var container = new MocklyBuilder().Build();
await container.StartAsync();
await container.AddMockAsync(new Mock(
    "ping",
    new MockRequest("GET", "/ping"),
    new MockResponse(200, """{"ok":true}""")));
using var http = new HttpClient();
var response = await http.GetAsync($"{container.GetHttpBaseAddress()}/ping");
```

### Python

```python
with MocklyContainer() as container:
    container.add_mock(Mock(
        id="ping",
        request=MockRequest(method="GET", path="/ping"),
        response=MockResponse(status=200, body='{"ok":true}'),
    ))
    response = urllib.request.urlopen(f"{container.get_http_base()}/ping")
```

### PHP

```php
$container = (new MocklyContainer())->start();
$container->addMock(new Mock(
    id: 'ping',
    request: new MockRequest(method: 'GET', path: '/ping'),
    response: new MockResponse(status: 200, body: '{"ok":true}'),
));
$body = file_get_contents($container->getHttpBase() . '/ping');
$container->stop();
```

### Rust

```rust
let container = MocklyContainer::new(MocklyImage::default().start()?);
container.add_mock(&Mock {
    id: "ping".into(),
    request: MockRequest { method: "GET".into(), path: "/ping".into(), headers: Default::default() },
    response: MockResponse { status: 200, body: Some(r#"{"ok":true}"#.into()), headers: Default::default(), delay: None },
})?;
let response = reqwest::blocking::get(format!("{}/ping", container.http_base()))?;
```

### Elixir

```elixir
config = Mockly.Testcontainers.Container.new()
{:ok, container} = Testcontainers.start_container(config)
api = Mockly.Testcontainers.Container.api_base_url(container)
{:ok, _} = Mockly.Testcontainers.Client.add_mock(api, %{
  "id" => "ping",
  "request" => %{"method" => "GET", "path" => "/ping"},
  "response" => %{"status" => 200, "body" => ~s({"ok":true})}
})
```

Full references:
- [Go](go.md)
- [Node.js / TypeScript](node.md)
- [Java](java.md)
- [Kotlin](kotlin.md)
- [.NET / C#](dotnet.md)
- [Python](python.md)
- [PHP](php.md)
- [Rust](rust.md)
- [Elixir](elixir.md)

---
