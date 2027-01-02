# mockly-testcontainers

Run Mockly in Docker-backed Java tests with Testcontainers.

- **Maven artifact:** `io.github.dever-labs:mockly-testcontainers`
- **Java package:** `io.mockly.testcontainers`
- **Image:** `ghcr.io/dever-labs/mockly:latest`

## Requirements

- Java 11+
- Docker

## Install

### Maven

```xml
<dependency>
  <groupId>io.github.dever-labs</groupId>
  <artifactId>mockly-testcontainers</artifactId>
  <version>0.19.0</version> <!-- x-release-please-version -->
  <scope>test</scope>
</dependency>
```

### Gradle

```groovy
testImplementation 'io.github.dever-labs:mockly-testcontainers:0.19.0' // x-release-please-version
```

## Quickstart

```java
import io.mockly.driver.model.Mock;
import io.mockly.driver.model.MockRequest;
import io.mockly.driver.model.MockResponse;
import io.mockly.testcontainers.MocklyContainer;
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

    private final HttpClient http = HttpClient.newHttpClient();

    @Test
    void returnsMockedUser() throws Exception {
        mockly.addMock(Mock.builder(
                "get-user",
                MockRequest.builder("GET", "/users/1").build(),
                MockResponse.builder(200).body("{\"id\":1}").build()
        ).build());

        HttpResponse<String> response = http.send(
                HttpRequest.newBuilder(URI.create(mockly.getHttpBase() + "/users/1")).GET().build(),
                HttpResponse.BodyHandlers.ofString());

        assertEquals(200, response.statusCode());
        assertEquals("{\"id\":1}", response.body());
    }
}
```

## When to use the testcontainers module

Use `mockly-testcontainers` when you want Docker-managed lifecycle, no native binary download, or the same Mockly environment in local tests and CI.

Use the driver client when you prefer starting the Mockly binary directly in the JVM.

## Construction and configuration

`MocklyContainer` extends `GenericContainer<MocklyContainer>`.

| API | Description |
|---|---|
| `new MocklyContainer()` | Start from the default Mockly image and default config. |
| `new MocklyContainer(String imageName)` | Override the Docker image name. |
| `withInlineConfig(String yaml)` | Replace `/config/mockly.yaml` with inline YAML before startup. |
| `getHttpBase()` | Return the mock HTTP base URL. |
| `getApiBase()` | Return the management API base URL. |

### Mock packs

| API | Description |
|---|---|
| `withPacks(String... refs)` | Append a top-level `packs:` block to the config (default or inline). |
| `withPackEntries(PackEntry... entries)` | The same for packs with remaps and capabilities (`io.mockly.driver.PackEntry`: `withPortOffset`, `withPathPrefix`, `withAllow`), checked with mockly's own rules. |
| `MocklyContainer.packId(ref)` | The `host/namespace/name` the `pack` overloads take. A host-less ref resolves against `mockly-packs.dever.dk`: the container does not see your `MOCKLY_DEFAULT_REGISTRY_HOST` (use `PackEntry.packId(ref, host)` if you set it in the container). |
| `withLockFile(Path)` | Copy the project's `mockly.lock` to `/config/mockly.lock`, next to the config. |
| `withFrozenLockfile()` / `withOffline()` / `withDenyYanked()` | Pass `--frozen-lockfile` / `--offline` / `--deny-yanked` to `mockly start`. |
| `withRegistryToken(host, token)` | Set `MOCKLY_REGISTRY_TOKEN_<HOST>` in the container's environment. |
| `withCacheDir(Path)` | Bind-mount a host directory as the pack cache (`MOCKLY_CACHE_DIR`); the container's UID 65532 must be able to write to it for downloads and `--frozen-lockfile`. |

A pack's mocks are served on the ports the pack declares, plus its port offset; expose them with `addExposedPort(port)` and read them with `getMappedPort(port)`:

```java
String ref = "registry.example.com/acme/hooks:^1.0.0";
MocklyContainer mockly = new MocklyContainer()
    .withPackEntries(PackEntry.of(ref).withPortOffset(100).withAllow(PackEntry.WEBHOOKS));
mockly.addExposedPort(8180); // the pack's 8080 + 100
mockly.start();
String hooksBase = "http://" + mockly.getHost() + ":" + mockly.getMappedPort(8180);
mockly.waitForCalls("hook", 1, Duration.ofSeconds(5), MocklyContainer.packId(ref));
```

### Custom YAML config

```java
MocklyContainer mockly = new MocklyContainer()
        .withInlineConfig(
                "mockly:\n"
                        + "  api:\n"
                        + "    port: 9091\n"
                        + "protocols:\n"
                        + "  http:\n"
                        + "    enabled: true\n"
                        + "    port: 8090\n");
```

## Management API helpers

| Method | Description |
|---|---|
| `addMock(Mock mock)` | Register a dynamic HTTP mock. |
| `listMocks()` / `updateMock(...)` / `patchMock(...)` / `deleteMock(...)` | Full mock-management parity with the Java driver. |
| `getState()` / `setState(...)` / `deleteState(...)` | Manage server state entries. |
| `reset()` | Remove dynamic mocks, deactivate scenarios, and clear faults. |
| `activateScenario(String id)` / `deactivateScenario(String id)` | Toggle configured scenarios. |
| `listScenarios()` / `createScenario(...)` / `getScenario(...)` / `updateScenario(...)` / `deleteScenario(...)` | Manage scenarios over the API. |
| `listActiveScenarios()` | Read active scenario state. |
| `setFault(FaultConfig config)` / `clearFault()` | Manage global HTTP faults. |
| `getApiLogs()` / `getLogs(String matchedId)` / `getLogsCount(...)` / `clearLogs()` | Read and clear parsed request logs. |
| `getCalls(...)` / `clearCalls(...)` / `clearAllCalls()` / `waitForCalls(...)` | Inspect and await per-mock call history. |

`getCalls`, `clearCalls`, `waitForCalls`, `getLogs`, `getLogsCount`, `getScenario`, `activateScenario`, `deactivateScenario`, `getState`, `setState` and `deleteState` have overloads taking a trailing `String pack`: a [mock pack](https://github.com/dever-labs/mockly/blob/main/docs/packs/using-packs.md)'s `host/namespace/name`, sent as `?pack=`, to address that pack's mock or scenario — or, for the state methods, that pack's own state namespace. A `null` pack means the local config's.

```java
mockly.activateScenario("payments-down", "registry.example.com/acme/payments");
```

## Model types

Use the `mockly-driver` model classes from `io.mockly.driver.model` (available transitively):

- `Mock`, `MockRequest`, `MockResponse`, `MockResponsePatch`
- `FaultConfig`
- `Scenario`, `ScenarioPatch`, `ActiveScenariosResponse`
- `CallEntry`, `CallSummary`

These use builders so test setup stays concise.
