# Mockly — Java Client

The Java client starts, controls, and stops a Mockly process from your JUnit tests.

## Install

### Maven

```xml
<dependency>
  <groupId>io.github.dever-labs</groupId>
  <artifactId>mockly-driver</artifactId>
  <version>0.19.0</version> <!-- x-release-please-version -->
  <scope>test</scope>
</dependency>
```

### Gradle

```groovy
testImplementation 'io.github.dever-labs:mockly-driver:0.19.0' // x-release-please-version
```

## Quickstart

```java
import io.mockly.driver.MocklyServer;
import io.mockly.driver.MocklyConfig;
import io.mockly.driver.model.*;

try (MocklyServer server = MocklyServer.ensure(MocklyConfig.builder().build())) {
    server.addMock(Mock.builder("get-user",
        MockRequest.builder("GET", "/users/1").build(),
        MockResponse.builder(200)
            .body("{\"id\":1,\"name\":\"Alice\"}")
            .header("Content-Type", "application/json")
            .build()
    ).build());

    // Point your service under test at server.httpBase
    // e.g. "http://127.0.0.1:45678"
}
```

## Factory methods

| Method | Description |
|---|---|
| `MocklyServer.ensure(config)` | Downloads the binary if not present, then starts the server. **Recommended for most cases.** |
| `MocklyServer.create(config)` | Starts using an already-installed binary. Throws if the binary is not found. |

Both implement `AutoCloseable` — safe to use with try-with-resources.

Both retry up to 3 times on ephemeral port conflicts.

## Configuration

```java
MocklyConfig config = MocklyConfig.builder()
    .scenarios(List.of(
        Scenario.builder("payment-fail", "Payment Failure")
            .patch(ScenarioPatch.builder("charge")
                .status(503)
                .body("{\"error\":\"unavailable\"}")
                .build())
            .build()
    ))
    .startupTimeoutMs(15_000)
    .build();

MocklyServer server = MocklyServer.ensure(config);
```

### Starting with mock packs

`pack(ref)` declares [mock packs](../packs/using-packs.md) (the `ref` of a
`packs:` entry in `mockly.yaml`) to merge into the server at startup:

```java
MocklyServer server = MocklyServer.create(MocklyConfig.builder()
    .pack("mockly-registry.acme.internal/payments-team/payments-api:^2.3.0")
    .lockFile(Path.of("src/test/resources/mockly.lock")) // the project's committed lock
    // .updateLock(true)                                 // write a changed lock back
    .frozenLockfile(System.getenv("CI") != null)
    .registryToken("mockly-registry.acme.internal", System.getenv("ACME_REGISTRY_TOKEN"))
    .build());
```

| Builder method | Description |
|---|---|
| `pack(ref)` / `packs(list)` | Pack references, written to the generated config's `packs:` list. |
| `pack(PackEntry)` / `packEntries(list)` | Packs with [remaps](../packs/using-packs.md#remaps-path_prefix-and-port_offset) and [capabilities](../packs/using-packs.md#capabilities-allow): `PackEntry.of(ref)` with `withPortOffset(int)` (0–65534), `withPathPrefix(String)` (`/orders`, `/api/v2`) and `withAllow(String...)` (`PackEntry.WEBHOOKS`, `SNMP_TRAPS`, `LOCAL_NETWORK`, `GLOBAL_FAULTS`). Checked with mockly's own rules (`PackEntry.validate()`) when added. |
| `lockFile(path)` | The project's `mockly.lock`. Copied next to the generated config before start, so the versions it pins are used. Starting fails when it does not exist, unless `updateLock(true)` is set (the write-back then creates it). |
| `updateLock(boolean)` | After a successful start, write the lock Mockly ended up with back to the lock file if it changed. Off by default, so tests never rewrite a committed lock on their own; turn it on (or run `mockly fetch`) to pin new packs. |
| `frozenLockfile(boolean)` | `mockly start --frozen-lockfile`: fail unless the lock pins exactly the declared packs, and verify every pack against it. |
| `offline(boolean)` | `mockly start --offline`: take packs from the lock and the local cache only. |
| `denyYanked(boolean)` | `mockly start --deny-yanked`: fail instead of warning when a pack version in use was [yanked](../packs/using-packs.md#yanked-and-deprecated-packs). Needs the network: combined with offline, starting fails before mockly runs. |
| `registryToken(host, token)` / `registryTokens(map)` | Set as `MOCKLY_REGISTRY_TOKEN_<HOST>` on the mockly process only (`RegistryTokens.envVarName(host)` gives the name). |

A pack that needs a port of its own and may fire its webhooks:

```java
String ref = "mockly-registry.acme.internal/orders-team/orders-api:^1.4.0";
MocklyServer server = MocklyServer.create(MocklyConfig.builder()
    .pack(PackEntry.of(ref)
        .withPortOffset(100)          // the pack's HTTP port 8080 becomes 8180
        .withPathPrefix("/orders")
        .withAllow(PackEntry.WEBHOOKS, PackEntry.LOCAL_NETWORK))
    .build());
CallSummary calls = server.getCalls("create-order", PackEntry.packId(ref));
```

`PackEntry.packId(ref)` returns the `host/namespace/name` id the `pack`
overloads take, reading the reference as mockly does: a reference without a
host resolves against `MOCKLY_DEFAULT_REGISTRY_HOST`, else
`mockly-packs.dever.dk` (`PackEntry.packId(ref, defaultHost)` names it
explicitly).

The pack cache is the usual one (`MOCKLY_CACHE_DIR`, or the user cache
directory), shared with the `mockly` CLI. A pack's mocks are served on the
ports the pack declares, plus its port offset — an HTTP pack on its own port is reachable at
`http://127.0.0.1:<that port>`, not at the server's HTTP base.

## API reference

### Mocks

```java
import io.mockly.driver.model.*;
import java.util.List;
import java.util.Map;

// Add a mock
server.addMock(Mock.builder("get-orders",
    MockRequest.builder("GET", "/orders")
        .header("Authorization", "Bearer *")
        .build(),
    MockResponse.builder(200)
        .body("[{\"id\":1}]")
        .header("Content-Type", "application/json")
        .delay("100ms")
        .build()
).build());

// Inspect the currently registered mocks
List<Mock> mocks = server.listMocks();

// Replace a mock definition
Mock updated = server.updateMock("get-orders", Mock.builder("get-orders",
    MockRequest.builder("GET", "/orders").build(),
    MockResponse.builder(200)
        .body("[{\"id\":1},{\"id\":2}]")
        .header("Content-Type", "application/json")
        .build()
).build());

// Patch only the response fields you want to change
Mock patched = server.patchMock("get-orders", MockResponsePatch.builder()
    .status(201)
    .body("[]")
    .header("X-Mock-Version", "v2")
    .delay("250ms")
    .build());

// Remove a mock
server.deleteMock("get-orders");
```

### Scenarios

```java
import io.mockly.driver.model.*;
import java.time.Duration;
import java.util.List;
import java.util.Map;

Scenario createdScenario = server.createScenario(Scenario.builder("slow-checkout", "Slow checkout")
    .description("Used for retry-path tests")
    .patch(ScenarioPatch.builder("charge")
        .status(503)
        .delay("750ms")
        .build())
    .build());

List<Scenario> scenarios = server.listScenarios();
Scenario loadedScenario = server.getScenario("slow-checkout");

Scenario updatedScenario = server.updateScenario("slow-checkout", Scenario.builder(
        loadedScenario.getId(),
        "Slow checkout v2")
    .description(loadedScenario.getDescription())
    .patches(loadedScenario.getPatches())
    .build());

// Activate a scenario before exercising your service
server.activateScenario("slow-checkout");
ActiveScenariosResponse activeScenarios = server.listActiveScenarios();
System.out.println(activeScenarios.getActive());

// Deactivate or delete it when you're done
server.deactivateScenario("slow-checkout");
server.deleteScenario("slow-checkout");
```

### Call verification

```java
CallSummary summary = server.waitForCalls("get-orders", 2, Duration.ofSeconds(5));
if (summary.getCount() != 2) {
    throw new IllegalStateException("Expected 2 calls, got " + summary.getCount());
}

CallSummary latestCalls = server.getCalls("get-orders");
System.out.println(latestCalls.getCalls().get(0).getPath());

server.clearCalls("get-orders");
server.clearAllCalls();
```

### State

```java
Map<String, String> state = server.getState();
System.out.println(state.get("order-status"));

Map<String, String> updatedState = server.setState(Map.of(
    "order-status", "pending",
    "retry-count", "1"
));
System.out.println(updatedState.get("retry-count"));

server.deleteState("retry-count");
```

#### Mocks from a pack

A mock from a [mock pack](../packs/using-packs.md) is addressed by its id together with the pack's `host/namespace/name` (without a version), which the client sends as the [management API](../reference/management-api.md#call-verification-http)'s `?pack=`. Leave the pack out and the call addresses the local config's mock, as before; log entries carry `matched_source`, the pack the matched mock came from.

```java
String pack = "registry.example.com/acme/payments";
CallSummary summary = server.getCalls("get-orders", pack);
server.waitForCalls("get-orders", 1, Duration.ofSeconds(5), pack);
server.clearCalls("get-orders", pack);
List<CallEntry> logs = server.getLogs("get-orders", pack); // logs.get(0).getMatchedSource()
```

The overloads taking a pack exist on `getCalls`, `clearCalls`, `waitForCalls`, `getLogs` and `getLogsCount`, in the driver and in `MocklyContainer`; a `null` pack means the local mock.

#### Scenarios and state from a pack

`getScenario`, `activateScenario` and `deactivateScenario` have the same overloads taking a pack — a pack's scenario is read-only, but it can be activated and deactivated — and so do `getState`, `setState` and `deleteState`, which then address that pack's own state namespace (it shares nothing with the local state or another pack's), in the driver and in `MocklyContainer`:

```java
server.activateScenario("payments-down", pack);
server.setState(Map.of("balance", "0"), pack);
Map<String, String> state = server.getState(pack);
server.deactivateScenario("payments-down", pack);
```

### Logs

```java
List<CallEntry> allLogs = server.getLogs();
List<CallEntry> matchedLogs = server.getLogs("get-orders");

int totalLogs = server.getLogsCount();
int matchedCount = server.getLogsCount("get-orders");
System.out.println(totalLogs + " total / " + matchedCount + " matched");
System.out.println(allLogs.isEmpty() ? null : allLogs.get(0).getPath());
System.out.println(matchedLogs.isEmpty() ? null : matchedLogs.get(0).getMatchedId());

server.clearLogs();
```

### Fault injection

```java
// Add latency and override status codes on all requests
server.setFault(FaultConfig.builder(true)
    .delay("500ms")
    .statusOverride(503)
    .errorRate(0.5)
    .build());

// Remove the fault
server.clearFault();
```

### Reset and stop

```java
// Reset all dynamic mocks, active scenarios, and faults; keeps startup config
server.reset();

// Stop (or use try-with-resources / @AfterAll)
server.stop();
```

## Integration with JUnit 5

### Shared server for a test class

```java
import io.mockly.driver.MocklyServer;
import io.mockly.driver.MocklyConfig;
import io.mockly.driver.model.*;
import org.junit.jupiter.api.*;

@TestInstance(TestInstance.Lifecycle.PER_CLASS)
class PaymentServiceTest {

    MocklyServer mockly;

    @BeforeAll
    void startMockly() throws Exception {
        mockly = MocklyServer.ensure(MocklyConfig.builder().build());
    }

    @AfterAll
    void stopMockly() throws Exception {
        if (mockly != null) mockly.stop();
    }

    @BeforeEach
    void reset() throws Exception {
        mockly.reset(); // isolate each test
    }

    @Test
    void returnsUserFromMock() throws Exception {
        mockly.addMock(Mock.builder("get-user",
            MockRequest.builder("GET", "/users/1").build(),
            MockResponse.builder(200).body("{\"id\":1}").build()
        ).build());

        // ... call your service, assert response ...
    }

    @Test
    void handles503ViaScenario() throws Exception {
        mockly.addMock(Mock.builder("charge",
            MockRequest.builder("POST", "/charge").build(),
            MockResponse.builder(200).body("{\"ok\":true}").build()
        ).build());

        mockly.activateScenario("payment-fail");

        // ... assert your service handles 503 gracefully ...
    }
}
```

### Try-with-resources (per-test isolation)

```java
@Test
void isolated() throws Exception {
    try (MocklyServer server = MocklyServer.ensure(MocklyConfig.builder().build())) {
        server.addMock(/* ... */);
        // ... test ...
    }
}
```

## Server properties

| Field | Description |
|---|---|
| `server.httpBase` | Base URL of the mock HTTP server, e.g. `http://127.0.0.1:45123` |
| `server.apiBase` | Base URL of the management API, e.g. `http://127.0.0.1:45124` |
| `server.httpPort` | Numeric HTTP port |
| `server.apiPort` | Numeric API port |

## Testcontainers

Mockly also ships a Docker-backed Testcontainers module for Java: Maven artifact `io.github.dever-labs:mockly-testcontainers` and package `io.mockly.testcontainers`.

Use it instead of the driver when you want Docker-managed lifecycle, no local binary download, and the same container image in local tests and CI.

### Install

```xml
<dependency>
  <groupId>io.github.dever-labs</groupId>
  <artifactId>mockly-testcontainers</artifactId>
  <version>0.19.0</version> <!-- x-release-please-version -->
  <scope>test</scope>
</dependency>
```

### Example

```java
import io.mockly.testcontainers.MocklyContainer;
import io.mockly.testcontainers.model.Mock;
import io.mockly.testcontainers.model.MockRequest;
import io.mockly.testcontainers.model.MockResponse;
import org.junit.jupiter.api.Test;
import org.testcontainers.junit.jupiter.Container;
import org.testcontainers.junit.jupiter.Testcontainers;

import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;

import static org.junit.jupiter.api.Assertions.assertEquals;

@Testcontainers
class PaymentServiceTest {
    @Container
    static MocklyContainer mockly = new MocklyContainer();

    @Test
    void returnsUserFromContainer() throws Exception {
        mockly.addMock(Mock.builder(
                "get-user",
                MockRequest.builder("GET", "/users/1").build(),
                MockResponse.builder(200).body("{\"id\":1}").build()
        ).build());

        HttpResponse<String> response = HttpClient.newHttpClient().send(
                HttpRequest.newBuilder(URI.create(mockly.getHttpBase() + "/users/1")).GET().build(),
                HttpResponse.BodyHandlers.ofString());

        assertEquals(200, response.statusCode());
        assertEquals("{\"id\":1}", response.body());
    }
}
```

### Key API

- `new MocklyContainer()` / `withInlineConfig(yaml)`
- Mock packs: `withPacks(refs...)` (appended to the config as `packs:`),
  `withPackEntries(entries...)` (`PackEntry` with a port offset, path prefix
  and allow list), `MocklyContainer.packId(ref)` (the id the `pack` overloads
  take; a host-less ref resolves against `mockly-packs.dever.dk`, since the
  container does not see your `MOCKLY_DEFAULT_REGISTRY_HOST`),
  `withLockFile(path)` (copied to `/config/mockly.lock`), `withFrozenLockfile()`,
  `withOffline()`, `withDenyYanked()`, `withRegistryToken(host, token)` (container environment),
  `withCacheDir(path)` (bind-mounted as `MOCKLY_CACHE_DIR`; writable by UID
  65532 for downloads and `--frozen-lockfile`); expose the ports a pack's own
  servers listen on — the pack's port plus its port offset — with `addExposedPort(port)`
- `getHttpBase()` / `getApiBase()`
- `addMock`, `deleteMock`, `reset`
- `activateScenario`, `deactivateScenario`
- `setFault`, `clearFault`

### Requirements

- Java 11+
- Docker

See `clients/java/testcontainers/README.md` for the full module reference.
