# Mockly — Node.js / TypeScript Client

The Node.js client starts, controls, and stops a Mockly process from your JavaScript or TypeScript tests.

## Install

```sh
npm install --save-dev @dever-labs/mockly-driver
# or
yarn add --dev @dever-labs/mockly-driver
```

The Mockly binary is downloaded automatically for your platform when you run `npm install`. You can also trigger it manually:

```sh
npx mockly-install
```

Running mockly standalone (not from a test suite)? Use the CLI wrapper instead:

```sh
npx @dever-labs/mockly-cli start --config mockly.yaml
```

See [`@dever-labs/mockly-cli`](https://www.npmjs.com/package/@dever-labs/mockly-cli) for details.

## Quickstart

```ts
import { MocklyServer } from '@dever-labs/mockly-driver'

const server = await MocklyServer.ensure()

await server.addMock({
  id: 'get-user',
  request: { method: 'GET', path: '/users/1' },
  response: {
    status: 200,
    body: JSON.stringify({ id: 1, name: 'Alice' }),
    headers: { 'Content-Type': 'application/json' },
  },
})

// Point your service under test at server.httpBase
const res = await fetch(`${server.httpBase}/users/1`)

await server.stop()
```

## Factory methods

| Method | Description |
|---|---|
| `MocklyServer.ensure(opts?)` | Downloads the binary if not present, then starts the server. **Recommended for most cases.** |
| `MocklyServer.create(opts?)` | Starts using an already-installed binary. Throws if the binary is not found. |

Both retry up to 3 times on ephemeral port conflicts.

## Configuration

```ts
const server = await MocklyServer.ensure({
  // Pre-load scenarios at startup
  scenarios: [
    {
      id: 'payment-fail',
      name: 'Payment Failure',
      patches: [
        { mock_id: 'charge', status: 503, body: '{"error":"unavailable"}' },
      ],
    },
  ],
  // Override install location
  binDir: '/opt/mockly',
})
```

### Starting with mock packs

`packs` declares [mock packs](../packs/using-packs.md) (the `ref` of a
`packs:` entry in `mockly.yaml`) to merge into the server at startup:

```ts
const server = await MocklyServer.create({
  packs: ['mockly-registry.acme.internal/payments-team/payments-api:^2.3.0'],
  lockFile: 'test/mockly.lock',     // the project's committed lock
  // updateLock: true,              // write a changed lock back to lockFile
  frozenLockfile: !!process.env.CI,
  registryTokens: { 'mockly-registry.acme.internal': process.env.ACME_REGISTRY_TOKEN! },
})
```

| Option | Description |
|---|---|
| `packs` | Pack references, or `PackEntry` objects (`{ ref, portOffset?, pathPrefix?, allow? }`) with [remaps](../packs/using-packs.md#remaps-path_prefix-and-port_offset) and [capabilities](../packs/using-packs.md#capabilities-allow), written to the generated config's `packs:` list. Entries are checked with mockly's own rules (`portOffset` 0–65534, a `pathPrefix` such as `/orders`, known `allow` names) before anything starts. |
| `lockFile` | The project's `mockly.lock`. Copied next to the generated config before start, so the versions it pins are used. Starting fails when it does not exist, unless `updateLock` is set (the write-back then creates it). |
| `updateLock` | After a successful start, write the lock Mockly ended up with back to `lockFile` if it changed. Default `false`, so tests never rewrite a committed lock on their own; turn it on (or run `mockly fetch`) to pin new packs. |
| `frozenLockfile` | `mockly start --frozen-lockfile`: fail unless the lock pins exactly the declared packs, and verify every pack against it. |
| `offline` | `mockly start --offline`: take packs from the lock and the local cache only. |
| `denyYanked` | `mockly start --deny-yanked`: fail instead of warning when a pack version in use was [yanked](../packs/using-packs.md#yanked-and-deprecated-packs). Needs the network: combined with offline, starting fails before mockly runs. |
| `startupTimeoutMs` | How long each start attempt waits for the management API (default 10000; must be positive). |
| `registryTokens` | Registry host (`host[:port]`) → token, set as `MOCKLY_REGISTRY_TOKEN_<HOST>` on the mockly process only (`registryTokenEnvVar(host)` gives the name). |

A pack that needs a port of its own and may fire its webhooks:

```ts
import { MocklyServer, packId } from '@dever-labs/mockly-driver'

const ref = 'mockly-registry.acme.internal/orders-team/orders-api:^1.4.0'
const server = await MocklyServer.create({
  packs: [{ ref, portOffset: 100, pathPrefix: '/orders', allow: ['webhooks', 'local-network'] }],
})
// The pack's HTTP port 8080 becomes 8180: http://127.0.0.1:8180/orders/...
const calls = await server.getCalls('create-order', { pack: packId(ref) })
```

`packId(ref)` returns the `host/namespace/name` id the `{ pack }` option
takes, reading the reference as mockly does: a reference without a host
resolves against `MOCKLY_DEFAULT_REGISTRY_HOST`, else `mockly-packs.dever.dk`
(`packId(ref, { defaultHost })` names it explicitly).

The pack cache is the usual one (`MOCKLY_CACHE_DIR`, or the user cache
directory), shared with the `mockly` CLI. A pack's mocks are served on the
ports the pack declares, plus its `portOffset` — an HTTP pack on its own port is reachable at
`http://127.0.0.1:<that port>`, not at `server.httpBase`. Address a pack's
mocks, scenarios and state with `{ pack: '<host/namespace/name>' }`.

## API reference

### Mocks

```ts
// Add a mock
await server.addMock({
  id: 'get-orders',
  request: {
    method: 'GET',
    path: '/orders',
    headers: { Authorization: 'Bearer *' },
  },
  response: {
    status: 200,
    body: '[{"id":1}]',
    headers: { 'Content-Type': 'application/json' },
    delay: '100ms',
  },
})

// Inspect the currently registered mocks
const mocks = await server.listMocks()

// Replace a mock definition
const updated = await server.updateMock('get-orders', {
  id: 'get-orders',
  request: { method: 'GET', path: '/orders' },
  response: {
    status: 200,
    body: '[{"id":1},{"id":2}]',
    headers: { 'Content-Type': 'application/json' },
  },
})

// Patch only the response fields you want to change
const patched = await server.patchMock('get-orders', {
  status: 201,
  body: '[]',
  headers: { 'X-Mock-Version': 'v2' },
  delay: '250ms',
})

// Remove a mock
await server.deleteMock('get-orders')
```

### Scenarios

```ts
const createdScenario = await server.createScenario({
  id: 'slow-checkout',
  name: 'Slow checkout',
  description: 'Used for retry-path tests',
  patches: [
    { mock_id: 'charge', status: 503, delay: '750ms' },
  ],
})

const scenarios = await server.listScenarios()
const loadedScenario = await server.getScenario('slow-checkout')

const updatedScenario = await server.updateScenario('slow-checkout', {
  ...loadedScenario,
  name: 'Slow checkout v2',
})

// Activate a scenario before exercising your service
await server.activateScenario('slow-checkout')
const activeScenarios = await server.listActiveScenarios()
console.log(activeScenarios.active)

// Deactivate or delete it when you're done
await server.deactivateScenario('slow-checkout')
await server.deleteScenario('slow-checkout')
```

### Call verification

```ts
const summary = await server.waitForCalls('get-orders', 2, '5s')
if (summary.count !== 2) {
  throw new Error(`expected 2 calls, got ${summary.count}`)
}

const latestCalls = await server.getCalls('get-orders')
console.log(latestCalls.calls[0]?.path)

await server.clearCalls('get-orders')
await server.clearAllCalls()
```

These address the local config's mock with that id; see [Mocks from a pack](#mocks-from-a-pack) for a pack's mock.

> `clearCalls`/`clearAllCalls` are for clearing call history mid-test without
> touching mocks, scenarios, or state. If you want a full reset between tests,
> `server.reset()` already clears recorded calls too — see [Reset and
> stop](#reset-and-stop).

### State

```ts
const state = await server.getState()
console.log(state['order-status'])

const updatedState = await server.setState({
  'order-status': 'pending',
  'retry-count': '1',
})
console.log(updatedState['retry-count'])

await server.deleteState('retry-count')
```

#### Mocks from a pack

A mock from a [mock pack](../packs/using-packs.md) is addressed by its id together with the pack's `host/namespace/name` (without a version), which the client sends as the [management API](../reference/management-api.md#call-verification-http)'s `?pack=`. Leave the pack out and the call addresses the local config's mock, as before; log entries carry `matched_source`, the pack the matched mock came from.

```ts
const pack = 'registry.example.com/acme/payments'
const summary = await server.getCalls('get-orders', { pack })
await server.waitForCalls('get-orders', 1, '5s', { pack })
await server.clearCalls('get-orders', { pack })
const logs = await server.getLogs('get-orders', { pack }) // logs[0].matched_source === pack
```

#### Scenarios and state from a pack

`getScenario`, `activateScenario` and `deactivateScenario` take the same `{ pack }` option — a pack's scenario is read-only, but it can be activated and deactivated — and so do `getState`, `setState` and `deleteState`, which then address that pack's own state namespace (it shares nothing with the local state or another pack's):

```ts
await server.activateScenario('payments-down', { pack })
await server.setState({ balance: '0' }, { pack })
const state = await server.getState({ pack })
await server.deactivateScenario('payments-down', { pack })
```

`@dever-labs/mockly-testcontainers` takes the same `{ pack }` option on `getCalls`, `clearCalls`, `waitForCalls`, `getLogs`, `getLogsCount`, `getScenario`, `activateScenario`, `deactivateScenario`, `getState`, `setState` and `deleteState`.

### Logs

```ts
const allLogs = await server.getLogs()
const matchedLogs = await server.getLogs('get-orders')

const totalLogs = await server.getLogsCount()
const matchedCount = await server.getLogsCount('get-orders')
console.log({ totalLogs, matchedCount, firstPath: allLogs[0]?.path, firstMatch: matchedLogs[0]?.matched_id })

await server.clearLogs()
```

### Fault injection

```ts
// Add latency and override status codes on all requests
await server.setFault({
  enabled: true,
  delay: '500ms',
  status: 503,
  error_rate: 0.5, // 50% of requests
})

// Remove the fault
await server.clearFault()
```

### Reset and stop

```ts
// Resets the server back to its startup state in one call: removes dynamic
// mocks, deactivates scenarios, clears fault injection, clears recorded
// calls/logs and call counts, and clears the state store. Mocks from the
// startup config are preserved. There's no need to also call
// clearAllCalls()/clearLogs() — reset() already covers them.
await server.reset()

// Kill the process
await server.stop()
```

## Integration with Jest

```ts
// tests/integration.test.ts
import { MocklyServer } from '@dever-labs/mockly-driver'

let server: MocklyServer

beforeAll(async () => {
  server = await MocklyServer.ensure()
})

afterAll(async () => {
  await server.stop()
})

beforeEach(async () => {
  await server.reset() // isolate each test
})

test('returns user from mock', async () => {
  await server.addMock({
    id: 'get-user',
    request: { method: 'GET', path: '/users/1' },
    response: { status: 200, body: '{"id":1,"name":"Alice"}' },
  })

  const res = await fetch(`${server.httpBase}/users/1`)
  expect(res.status).toBe(200)
})

test('handles 503 via scenario', async () => {
  await server.addMock({
    id: 'charge',
    request: { method: 'POST', path: '/charge' },
    response: { status: 200, body: '{"ok":true}' },
  })
  await server.activateScenario('payment-fail')

  const res = await fetch(`${server.httpBase}/charge`, { method: 'POST' })
  expect(res.status).toBe(503)
})
```

## Integration with Vitest

```ts
// vitest.config.ts
import { defineConfig } from 'vitest/config'
export default defineConfig({ test: { globalSetup: './tests/setup.ts' } })

// tests/setup.ts
import { MocklyServer } from '@dever-labs/mockly-driver'

let server: MocklyServer

export async function setup() {
  server = await MocklyServer.ensure()
  process.env.MOCK_BASE = server.httpBase
}

export async function teardown() {
  await server.stop()
}
```

## Server properties

| Property | Description |
|---|---|
| `server.httpBase` | Base URL of the mock HTTP server, e.g. `http://127.0.0.1:45123` |
| `server.apiBase` | Base URL of the management API, e.g. `http://127.0.0.1:45124` |
| `server.httpPort` | Numeric HTTP port |
| `server.apiPort` | Numeric API port |

## Testcontainers

Mockly also ships a Docker-backed Node.js / TypeScript testcontainers module: `@dever-labs/mockly-testcontainers`.

Use it instead of the driver when you want Docker-managed lifecycle, no local binary download, and the same container image in local tests and CI.

### Install

```sh
npm i -D @dever-labs/mockly-testcontainers testcontainers
```

### Example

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

### Key API

- `MocklyContainerBuilder.withInlineConfig(yaml)`
- `withOptions({ packs, lockFile, frozenLockfile, offline, denyYanked, registryTokens, cacheDir, exposedPorts })`:
  packs are appended to the config as `packs:`, the lock is copied to
  `/config/mockly.lock`, tokens go into the container environment, `cacheDir`
  is bind-mounted as `MOCKLY_CACHE_DIR` (writable by UID 65532 for downloads
  and `--frozen-lockfile`), and `exposedPorts` exposes the ports a pack's own
  servers listen on — the pack's port plus its `portOffset` — (`getMappedPort(port)`).
  A `packs` entry can be a `PackEntry` (`{ ref, portOffset, pathPrefix, allow }`)
- `packId(ref)`: the `host/namespace/name` the `{ pack }` option takes; a
  host-less ref resolves against `mockly-packs.dever.dk`, since the container
  does not see your `MOCKLY_DEFAULT_REGISTRY_HOST`
- `StartedMocklyContainer.getHttpBase()` / `getApiBase()`
- `addMock`, `deleteMock`, `reset`
- `activateScenario`, `deactivateScenario`
- `setFault`, `clearFault`

### Requirements

- Node 18+
- Docker

See `clients/node-testcontainers/README.md` for the full module reference.
