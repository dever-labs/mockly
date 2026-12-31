// End-to-end: a pack published to a local `mockly registry serve` is pulled
// in by the driver with a port offset and a path prefix, and its mock is
// addressed through the ?pack= helpers with packId(). Needs a real mockly
// binary in MOCKLY_E2E_BINARY (go build -o /tmp/mockly ./cmd/mockly from the
// repo root); skipped without it:
//
//   MOCKLY_E2E_BINARY=/tmp/mockly npx vitest run tests/packs.e2e.test.ts
import { describe, it, expect, beforeAll, afterAll } from 'vitest'
import { spawn, spawnSync, ChildProcess } from 'child_process'
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'fs'
import { tmpdir } from 'os'
import { join } from 'path'
import { MocklyServer, getFreePort, packId, registryTokenEnvVar } from '../src/index.js'

const BIN = process.env.MOCKLY_E2E_BINARY

describe.skipIf(!BIN)('packs end to end', () => {
  let dir: string
  let registry: ChildProcess | undefined
  let registryOut = ''
  let server: MocklyServer | undefined
  const saved = { bin: process.env.MOCKLY_BINARY_PATH, cache: process.env.MOCKLY_CACHE_DIR }

  beforeAll(() => {
    dir = mkdtempSync(join(tmpdir(), 'mockly-node-e2e-'))
    process.env.MOCKLY_BINARY_PATH = BIN
    process.env.MOCKLY_CACHE_DIR = join(dir, 'cache')
  })

  afterAll(async () => {
    await server?.stop()
    registry?.kill()
    for (const [key, value] of [['MOCKLY_BINARY_PATH', saved.bin], ['MOCKLY_CACHE_DIR', saved.cache]] as const) {
      if (value === undefined) delete process.env[key]
      else process.env[key] = value
    }
    rmSync(dir, { recursive: true, force: true })
  })

  it('serves a pack mock under its offset port and prefix, addressed by packId', async () => {
    const regPort = await getFreePort()
    const servedPort = await getFreePort()
    const portOffset = 7
    const host = `localhost:${regPort}`
    const token = 'e2e-registry-token'

    writeFileSync(
      join(dir, 'registry.yaml'),
      `listen: "127.0.0.1:${regPort}"\nstorage: ${JSON.stringify(join(dir, 'storage'))}\ntokens:\n  - name: e2e\n    env: E2E_REGISTRY_TOKEN\n    publish: ["*"]\n`,
    )
    registry = spawn(BIN!, ['registry', 'serve', '--config', join(dir, 'registry.yaml')], {
      env: { ...process.env, E2E_REGISTRY_TOKEN: token },
    })
    registry.stdout?.on('data', (d) => (registryOut += d))
    registry.stderr?.on('data', (d) => (registryOut += d))
    const deadline = Date.now() + 15_000
    for (;;) {
      const ok = await fetch(`http://127.0.0.1:${regPort}/readyz`).then((r) => r.ok, () => false)
      if (ok) break
      if (Date.now() > deadline) throw new Error(`registry not ready: ${registryOut}`)
      await new Promise((r) => setTimeout(r, 100))
    }

    // The pack declares servedPort - portOffset; the entry moves it to servedPort.
    const src = join(dir, 'src')
    mkdirSync(src)
    writeFileSync(join(src, 'pack.yaml'), 'description: node driver e2e pack\n')
    writeFileSync(
      join(src, 'mockly.yaml'),
      `protocols:\n  http:\n    enabled: true\n    port: ${servedPort - portOffset}\n    mocks:\n      - id: hello\n        request: {method: GET, path: /hello}\n        response: {status: 200, body: from-pack}\n`,
    )
    const ref = `${host}/acme/hello:^1.0.0`
    const pub = spawnSync(BIN!, ['publish', src, '-t', `${host}/acme/hello:1.0.0`], {
      env: { ...process.env, [registryTokenEnvVar(host)]: token },
      encoding: 'utf-8',
    })
    expect(pub.status, `mockly publish: ${pub.stdout}${pub.stderr}`).toBe(0)

    server = await MocklyServer.create({ packs: [{ ref, portOffset, pathPrefix: '/p' }] })

    const hit = await fetch(`http://127.0.0.1:${servedPort}/p/hello`)
    expect(hit.status).toBe(200)
    expect(await hit.text()).toBe('from-pack')
    expect((await fetch(`http://127.0.0.1:${servedPort}/hello`)).status).toBe(404)

    const pack = packId(ref)
    expect(pack).toBe(`${host}/acme/hello`)
    const calls = await server.getCalls('hello', { pack })
    expect(calls.count).toBe(1)
    const logs = await server.getLogs('hello', { pack })
    expect(logs[0]?.matched_source).toBe(pack)
    await server.clearCalls('hello', { pack })
    expect((await server.getCalls('hello', { pack })).count).toBe(0)
  }, 60_000)
})
