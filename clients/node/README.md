# @dever-labs/mockly-driver

Node.js client for [Mockly](https://github.com/dever-labs/mockly) — start, stop, and control Mockly HTTP mock servers from Node.js test suites.

```ts
import { MocklyServer } from '@dever-labs/mockly-driver'

const server = await MocklyServer.ensure() // download binary if needed, then start

await server.addMock({
  id: 'get-users',
  request: { method: 'GET', path: '/users' },
  response: { status: 200, body: '[{"id":1}]', headers: { 'Content-Type': 'application/json' } },
})

const res = await fetch(`${server.httpBase}/users`)
// → 200 [{"id":1}]

await server.stop()
```

## Installation

```sh
npm install --save-dev @dever-labs/mockly-driver
```

The Mockly binary is downloaded automatically for your platform when you run `npm install`. You can also trigger it manually:

```sh
npx mockly-install
```

Works from both ESM (`import`) and CommonJS (`require`) consumers — the package ships a dual build (`dist/index.js` for `import`, `dist/index.cjs` for `require`), so it loads correctly in CJS test loaders too (e.g. Playwright's spec transpilation).

---

## Usage

### `MocklyServer.ensure(opts?)` _(recommended)_

Downloads the binary if missing, then starts the server.

```ts
const server = await MocklyServer.ensure()
```

### `MocklyServer.create(opts?)`

Starts the server using an already-installed binary. Throws if the binary is not found.

```ts
const server = await MocklyServer.create()
```

### Test framework integration

```ts
// vitest / jest
import { MocklyServer } from '@dever-labs/mockly-driver'

let server: MocklyServer

beforeAll(async () => {
  server = await MocklyServer.ensure()
}, 30_000)

afterAll(() => server?.stop())

beforeEach(() => server.reset()) // isolate each test

it('returns 200', async () => {
  await server.addMock({
    id: 'ping',
    request: { method: 'GET', path: '/ping' },
    response: { status: 200, body: 'pong' },
  })
  const res = await fetch(`${server.httpBase}/ping`)
  expect(res.status).toBe(200)
})
```

---

## Management API

### `server.addMock(mock)`

Adds an HTTP mock. Mocks are matched in insertion order — first match wins.

```ts
await server.addMock({
  id: 'create-user',
  request: {
    method: 'POST',
    path: '/users',
    headers: { Authorization: 'Bearer mytoken' }, // exact match
  },
  response: {
    status: 201,
    body: '{"id":42}',
    headers: { 'Content-Type': 'application/json' },
    delay: '50ms',
  },
})
```

> **Note:** Header matching is exact. Place mocks with header constraints _before_ less-specific fallbacks.

`request` also accepts `query` (required query params — `*` matches any value) and `auth` (a required authentication scheme: `bearer`, `basic`, `api_key`, `ntlm`, or `digest`):

```ts
await server.addMock({
  id: 'list-users-for-tenant',
  request: {
    method: 'GET',
    path: '/users',
    query: { tenant: '*' },
    auth: { type: 'bearer', token: '*' },
  },
  response: { status: 200, body: '[]' },
})
```

### `server.deleteMock(id)`

Removes a mock by id.

### `server.reset()`

Resets the server back to its startup state in a single call: removes dynamically added mocks (mocks defined in startup config are preserved), deactivates scenarios, clears fault injection, clears all recorded calls/logs and call counts, and clears the state store. There's no need to also call `clearAllCalls()` or `clearLogs()` — `reset()` already covers them. Call in `beforeEach`/`afterEach` to keep tests isolated.

### Scenarios

Scenarios override mock responses when activated — useful for simulating outage modes.

```ts
const server = await MocklyServer.ensure({
  scenarios: [
    {
      id: 'auth-down',
      name: 'Auth service unavailable',
      patches: [{ mock_id: 'token-endpoint', status: 503, body: '{"error":"down"}' }],
    },
  ],
})

await server.addMock({
  id: 'token-endpoint',
  request: { method: 'POST', path: '/token' },
  response: { status: 200, body: '{"access_token":"abc"}' },
})

// Normal operation
const r1 = await fetch(`${server.httpBase}/token`, { method: 'POST' })
// → 200

await server.activateScenario('auth-down')

const r2 = await fetch(`${server.httpBase}/token`, { method: 'POST' })
// → 503

await server.deactivateScenario('auth-down')
```

### Mock packs

The helpers that address a mock, scenario or state — `getCalls`, `clearCalls`, `waitForCalls`, `getLogs`, `getLogsCount`, `getScenario`, `activateScenario`, `deactivateScenario`, `getState`, `setState` and `deleteState` — take an optional `{ pack }`: a [mock pack](https://github.com/dever-labs/mockly/blob/main/docs/packs/using-packs.md)'s `host/namespace/name`, sent as `?pack=`. A pack's scenario is read-only but can be activated and deactivated; the state helpers then address that pack's own state namespace.

```ts
const pack = 'registry.example.com/acme/payments'
await server.activateScenario('payments-down', { pack })
await server.setState({ balance: '0' }, { pack })
```

#### Starting with packs

`packs` (references as in a `packs:` entry's `ref`) are written to the generated config. `lockFile` is the project's `mockly.lock`, copied next to that config before start so its pins are used; `updateLock: true` writes a changed lock back (off by default). `frozenLockfile`, `offline` and `denyYanked` pass `--frozen-lockfile` / `--offline` / `--deny-yanked`, and `registryTokens` (host → token) sets `MOCKLY_REGISTRY_TOKEN_<HOST>` on the mockly process only:

```ts
const server = await MocklyServer.create({
  packs: ['registry.example.com/acme/payments:^1.0.0'],
  lockFile: 'test/mockly.lock',
  frozenLockfile: true,
  registryTokens: { 'registry.example.com': process.env.REGISTRY_TOKEN! },
})
```

An entry of `packs` can also be a `PackEntry` — `{ ref, portOffset?, pathPrefix?, allow? }` — to give the pack a port of its own, confine it to a path prefix, or grant it capabilities (`'webhooks'`, `'snmp-traps'`, `'local-network'`, `'global-faults'`). Entries are checked with mockly's own rules before anything starts. `packId(ref)` turns a reference into the `host/namespace/name` the `{ pack }` option takes (a host-less ref resolves against `MOCKLY_DEFAULT_REGISTRY_HOST`, else `mockly-packs.dever.dk`):

```ts
import { MocklyServer, packId } from '@dever-labs/mockly-driver'

const ref = 'registry.example.com/acme/hooks:^1.0.0'
const server = await MocklyServer.create({
  packs: [{ ref, portOffset: 100, pathPrefix: '/hooks', allow: ['webhooks'] }],
})
// The pack's port 8080 is served on 8180, its mocks under /hooks.
const calls = await server.getCalls('hook', { pack: packId(ref) }) // 'registry.example.com/acme/hooks'
```

A pack's mocks are served on the ports the pack declares, plus its `portOffset`.

### Fault injection

```ts
// Delay every response by 200 ms
await server.setFault({ enabled: true, delay: '200ms' })

// Override all responses with 503
await server.setFault({ enabled: true, status: 503 })

// Randomly fail 30% of requests
await server.setFault({ enabled: true, status: 503, error_rate: 0.3 })

await server.clearFault()
```

---

## Binary installation

The binary is downloaded automatically on `npm install` via a postinstall script. The version downloaded always matches the npm package version.

### Manual install

```sh
npx mockly-install
```

Or programmatically:

```ts
import { install } from '@dever-labs/mockly-driver'
await install()
```

### Artifactory / internal mirror

Set `MOCKLY_DOWNLOAD_BASE_URL` to your mirror's base URL (the path up to and including the version segment prefix):

```sh
MOCKLY_DOWNLOAD_BASE_URL=https://artifactory.company.com/artifactory/github-releases/dever-labs/mockly/releases/download \
  npx mockly-install
```

Artifactory setup: create a **Generic Remote Repository** pointing to `https://github.com` and enable "Store Artifacts Locally". The download URL then becomes `https://<artifactory>/artifactory/<repo>/dever-labs/mockly/releases/download`.

Every download is verified against the release's `checksums.txt`, so a mirror must serve it next to the binaries (`<base>/<version>/checksums.txt`); a missing file, an unlisted asset or a mismatch fails the install.

Downloads must use https, redirects included: an `http://` base URL, or a redirect to http, is refused unless `MOCKLY_ALLOW_INSECURE_DOWNLOAD=1` is set (exactly `1`; over http, `checksums.txt` comes over the same unprotected connection, so it proves nothing).

### HTTP / HTTPS proxy

Set `HTTPS_PROXY` or `HTTP_PROXY` before running the install:

```sh
HTTPS_PROXY=https://proxy.company.com:3128 npx mockly-install
```

Proxy authentication is supported via the proxy URL: `https://user:pass@proxy:3128`.

> **Note:** If your proxy username or password contains special characters (e.g. `@`, `:`, `/`), URL-encode them first — e.g. `p@ss` → `p%40ss`.

> **Tip:** For Artifactory, `MOCKLY_DOWNLOAD_BASE_URL` is simpler and more reliable than `HTTPS_PROXY`.

### Air-gapped environments

Pre-stage the binary and point to it:

```sh
# On a machine with internet access:
npx mockly-install

# Copy bin/mockly[.exe] to the air-gapped machine, then:
MOCKLY_BINARY_PATH=/opt/tools/mockly npx vitest run
```

Or set `MOCKLY_NO_INSTALL=true` to make a missing binary a hard error:

```sh
MOCKLY_NO_INSTALL=true npx vitest run  # fails fast if binary not staged
```

### Environment variable reference

| Variable | Description |
|---|---|
| `MOCKLY_BINARY_PATH` | Absolute path to a pre-existing binary. Skips all download logic. |
| `MOCKLY_DOWNLOAD_BASE_URL` | Base URL override for binary downloads (Artifactory / mirrors). |
| `MOCKLY_VERSION` | Binary version to install. Defaults to the installed package version. |
| `MOCKLY_NO_INSTALL` | If set, fail with instructions instead of downloading. |
| `MOCKLY_ALLOW_INSECURE_DOWNLOAD` | Set to `1` to allow downloading over plain http (an `http://` mirror, or a redirect to one; `HTTP_PROXY` is honoured for it). Refused otherwise. |
| `HTTPS_PROXY` / `HTTP_PROXY` | Route downloads through an HTTP proxy (supports CONNECT). |

---

## Requirements

- Node.js ≥ 18
- Platforms: Linux (x64/arm64), macOS (x64/arm64), Windows (x64)

## License

MIT
