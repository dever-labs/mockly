# @dever-labs/mockly-testcontainers

Run Mockly in Docker-backed Node.js and TypeScript tests with `testcontainers`.

The package starts `ghcr.io/dever-labs/mockly:latest`, waits for the management API to be ready, and exposes helper methods for mocks, scenarios, faults, calls, state, and logs.

## Requirements

- Node 18+
- Docker
- `testcontainers` 10+

## Install

```sh
npm i -D @dever-labs/mockly-testcontainers testcontainers
```

## Quickstart

```ts
import assert from 'node:assert/strict'
import { MocklyContainerBuilder } from '@dever-labs/mockly-testcontainers'

const container = await new MocklyContainerBuilder().start()

try {
  await container.addMock({
    id: 'get-user',
    request: { method: 'GET', path: '/users/1' },
    response: { status: 200, body: '{"id":1}' },
  })

  const response = await fetch(`${container.getHttpBase()}/users/1`)
  assert.equal(response.status, 200)
  assert.equal(await response.text(), '{"id":1}')
} finally {
  await container.stop()
}
```

## When to use the testcontainers module

Use `@dever-labs/mockly-testcontainers` when you want Docker-managed lifecycle, no native binary download, or a consistent Mockly environment across laptops and CI.

Use `@dever-labs/mockly-driver` when you want to run the Mockly binary directly in the test process instead.

## Builder API

`MocklyContainerBuilder` configures the container before startup.

| Method | Description |
|---|---|
| `new MocklyContainerBuilder()` | Create a builder with the default image and default config. |
| `withImage(image)` | Override the Docker image. |
| `withInlineConfig(yaml)` | Replace `/config/mockly.yaml` with inline YAML. |
| `withOptions(options)` | Generate `/config/mockly.yaml` from typed options such as `scenarios`. |
| `start()` | Start the container and return a `StartedMocklyContainer`. |

### Custom YAML config

```ts
const container = await new MocklyContainerBuilder()
  .withInlineConfig(`mockly:
  api:
    port: 9091
protocols:
  http:
    enabled: true
    port: 8090
`)
  .start()
```

### Typed startup options

```ts
const container = await new MocklyContainerBuilder()
  .withOptions({
    scenarios: [
      {
        id: 'payments-down',
        name: 'Payments down',
        patches: [{ mock_id: 'charge', status: 503 }],
      },
    ],
  })
  .start()
```

### Mock packs

`withOptions` also takes `packs` (appended to the config — generated or inline — as `packs:`), `lockFile` (a host path copied to `/config/mockly.lock`), `frozenLockfile`, `offline`, `denyYanked`, `registryTokens` (host → token, set as `MOCKLY_REGISTRY_TOKEN_<HOST>` in the container), `cacheDir` (a host directory bind-mounted as the pack cache, `MOCKLY_CACHE_DIR`; the container's UID 65532 must be able to write to it for downloads and `--frozen-lockfile`) and `exposedPorts` (ports a pack's own servers listen on; read them with `getMappedPort(port)`):

```ts
const container = await new MocklyContainerBuilder()
  .withOptions({
    packs: ['registry.example.com/acme/payments:^1.0.0'],
    lockFile: 'test/mockly.lock',
    frozenLockfile: true,
    offline: true,
    cacheDir: '/ci/cache/mockly',
    exposedPorts: [8080],
  })
  .start()
const paymentsBase = `http://${container.getHost()}:${container.getMappedPort(8080)}`
```

An entry of `packs` can also be a `PackEntry` — `{ ref, portOffset?, pathPrefix?, allow? }` — checked with mockly's own rules before a container is created. A pack's ports move by its `portOffset`, so expose the moved port. `packId(ref)` gives the `host/namespace/name` the `{ pack }` option takes; a host-less ref resolves against `mockly-packs.dever.dk` (the container does not see your `MOCKLY_DEFAULT_REGISTRY_HOST`; pass `{ defaultHost }` if you set it in the container):

```ts
import { MocklyContainerBuilder, packId } from '@dever-labs/mockly-testcontainers'

const ref = 'registry.example.com/acme/hooks:^1.0.0'
const container = await new MocklyContainerBuilder()
  .withOptions({
    packs: [{ ref, portOffset: 100, allow: ['webhooks'] }],
    exposedPorts: [8180], // the pack's 8080 + 100
  })
  .start()
const hooksBase = `http://${container.getHost()}:${container.getMappedPort(8180)}`
await container.waitForCalls('hook', 1, '5s', { pack: packId(ref) })
```

## Started container API

| Method | Description |
|---|---|
| `getHttpBase()` | Base URL of the mock HTTP server. |
| `getApiBase()` | Base URL of the management API. |
| `stop()` | Stop and remove the container. |
| `addMock(mock)` | Register a dynamic HTTP mock. |
| `listMocks()` | List configured HTTP mocks. |
| `updateMock(id, mock)` | Replace a mock and return the updated value. |
| `patchMock(id, patch)` | Patch a mock response and return the updated value. |
| `deleteMock(id)` | Delete a mock by ID. |
| `getState(options?)` | Read the state map. |
| `setState(kvMap, options?)` | Merge/replace state and return the updated map. |
| `deleteState(key, options?)` | Delete a single state key. |
| `reset()` | Reset to startup state: remove dynamic mocks, deactivate scenarios, clear faults, clear recorded calls/logs and call counts, and clear state. |
| `listScenarios()` | List configured scenarios. |
| `createScenario(scenario)` | Create a scenario. |
| `getScenario(id, options?)` | Read a scenario by ID. |
| `updateScenario(id, scenario)` | Replace a scenario and return the updated value. |
| `deleteScenario(id)` | Delete a scenario. |
| `listActiveScenarios()` | Read active scenario state. |
| `activateScenario(id, options?)` | Activate a configured scenario. |
| `deactivateScenario(id, options?)` | Deactivate a configured scenario. |
| `setFault(config)` | Apply a global HTTP fault. |
| `clearFault()` | Remove the active fault. |
| `getLogs(matchedId?, options?)` | Read parsed request logs. |
| `getLogsCount(matchedId?, options?)` | Count request logs. |
| `clearLogs()` | Clear stored request logs. |
| `getCalls(mockId, options?)` | Read recorded calls for one mock. |
| `clearCalls(mockId, options?)` | Clear recorded calls for one mock. |
| `clearAllCalls()` | Clear recorded calls for all mocks. |
| `waitForCalls(mockId, count?, timeout?, options?)` | Wait for recorded calls on one mock. |

`options` is `{ pack?: string }`: a [mock pack](https://github.com/dever-labs/mockly/blob/main/docs/packs/using-packs.md)'s `host/namespace/name`, sent as `?pack=`, to address that pack's mock or scenario — or, for the state helpers, that pack's own state namespace. Left out, the local config's.

```ts
await container.activateScenario('payments-down', { pack: 'registry.example.com/acme/payments' })
```

## Exported types

The package also exports these TypeScript types:

- `ActiveScenariosResponse`
- `CallEntry`
- `CallSummary`
- `FaultConfig`
- `HttpMock`
- `MockRequest`
- `MockResponse`
- `MockResponsePatch`
- `MocklyServerOptions`
- `Scenario`
- `ScenarioPatch`
