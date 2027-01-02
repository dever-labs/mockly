// End-to-end: a pack published to a local `mockly registry serve` is pulled
// in by the driver with a port offset and a path prefix, and its mock is
// addressed through the ?pack= helpers with packId(): its calls and logs, its
// scenario and its state namespace. Needs a real mockly binary in
// MOCKLY_E2E_BINARY or MOCKLY_BINARY (go build -o /tmp/mockly ./cmd/mockly
// from the repo root); skipped without it, a failure on CI:
//
//   MOCKLY_BINARY=/tmp/mockly npx vitest run tests/packs.e2e.test.ts
import { describe, it, expect, beforeAll, afterAll } from 'vitest'
import { spawn, spawnSync, ChildProcess } from 'child_process'
import { createServer, Server } from 'http'
import { createServer as createNetServer } from 'net'
import type { AddressInfo } from 'net'
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'fs'
import { tmpdir } from 'os'
import { join } from 'path'
import { MocklyServer, getFreePort, packId, registryTokenEnvVar } from '../src/index.js'
import { realBinary } from './realBinary.js'

const BIN = realBinary('MOCKLY_E2E_BINARY', 'MOCKLY_BINARY')

/** A free port below the usual ephemeral range, so the ports the OS hands out (getFreePort, MocklyServer.create's own) can't take it before mockly binds it. */
async function freeLowPort(): Promise<number> {
  for (let i = 0; i < 50; i++) {
    const port = 20000 + Math.floor(Math.random() * 10000)
    const free = await new Promise<boolean>((resolve) => {
      const srv = createNetServer()
      srv.once('error', () => resolve(false))
      srv.listen(port, '127.0.0.1', () => srv.close(() => resolve(true)))
    })
    if (free) return port
  }
  throw new Error('no free port in 20000-29999')
}

describe.skipIf(!BIN)('packs end to end', () => {
  let dir: string
  let registry: ChildProcess | undefined
  let registryOut = ''
  let server: MocklyServer | undefined
  let hookServer: Server | undefined
  const saved = { bin: process.env.MOCKLY_BINARY_PATH, cache: process.env.MOCKLY_CACHE_DIR }

  beforeAll(() => {
    dir = mkdtempSync(join(tmpdir(), 'mockly-node-e2e-'))
    process.env.MOCKLY_BINARY_PATH = BIN
    process.env.MOCKLY_CACHE_DIR = join(dir, 'cache')
  })

  afterAll(async () => {
    await server?.stop()
    hookServer?.close()
    if (registry && registry.exitCode === null && registry.signalCode === null) {
      const exited = new Promise((resolve) => registry!.once('exit', resolve))
      registry.kill()
      await exited
    }
    for (const [key, value] of [['MOCKLY_BINARY_PATH', saved.bin], ['MOCKLY_CACHE_DIR', saved.cache]] as const) {
      if (value === undefined) delete process.env[key]
      else process.env[key] = value
    }
    rmSync(dir, { recursive: true, force: true })
  })

  it('serves a pack mock under its offset port and prefix, addressed by packId', async () => {
    // The registry binds its port at once; the pack's port is only bound by
    // the mockly MocklyServer.create starts, so it comes from outside the
    // range the OS hands out.
    const regPort = await getFreePort()
    const servedPort = await freeLowPort()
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
    registry.on('error', (e) => (registryOut += `spawn error: ${e.message}\n`))
    registry.stdout?.on('data', (d) => (registryOut += d))
    registry.stderr?.on('data', (d) => (registryOut += d))
    const deadline = Date.now() + 15_000
    for (;;) {
      const ok = await fetch(`http://127.0.0.1:${regPort}/readyz`).then((r) => r.ok, () => false)
      if (ok) break
      if (Date.now() > deadline) throw new Error(`registry not ready: ${registryOut}`)
      await new Promise((r) => setTimeout(r, 100))
    }

    // The pack's webhook goes to a local server: it only fires when the entry
    // allows webhooks, and only reaches loopback with local-network as well.
    const hooks: string[] = []
    hookServer = createServer((req, res) => {
      let body = ''
      req.on('data', (d) => (body += d))
      req.on('end', () => {
        hooks.push(body)
        res.end('ok')
      })
    })
    await new Promise<void>((resolve) => hookServer!.listen(0, '127.0.0.1', resolve))
    const hookPort = (hookServer.address() as AddressInfo).port

    // The pack declares servedPort - portOffset; the entry moves it to servedPort.
    // Its mock's body reads the pack's state, and its scenario patches it.
    const src = join(dir, 'src')
    mkdirSync(src)
    writeFileSync(join(src, 'pack.yaml'), 'description: node driver e2e pack\n')
    writeFileSync(
      join(src, 'mockly.yaml'),
      `protocols:\n  http:\n    enabled: true\n    port: ${servedPort - portOffset}\n    mocks:\n      - id: hello\n        request: {method: GET, path: /hello}\n        response: {status: 200, body: 'from-pack{{state "mode"}}'}\n        webhooks:\n          - url: "http://127.0.0.1:${hookPort}/hook"\n            method: POST\n            body: hooked\n` +
        `scenarios:\n  - id: down\n    name: Down\n    patches:\n      - mock_id: hello\n        status: 503\n        body: pack-down\n`,
    )
    const ref = `${host}/acme/hello:^1.0.0`
    const pub = spawnSync(BIN!, ['publish', src, '-t', `${host}/acme/hello:1.0.0`], {
      env: { ...process.env, [registryTokenEnvVar(host)]: token },
      encoding: 'utf-8',
    })
    expect(pub.status, `mockly publish: ${pub.stdout}${pub.stderr}`).toBe(0)

    server = await MocklyServer.create({
      packs: [{ ref, portOffset, pathPrefix: '/p', allow: ['webhooks', 'local-network'] }],
    })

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
    // allow reached mockly: the pack's webhook fired, to loopback.
    const hookDeadline = Date.now() + 10_000
    while (hooks.length === 0 && Date.now() < hookDeadline) await new Promise((r) => setTimeout(r, 50))
    expect(hooks).toEqual(['hooked'])

    await server.clearCalls('hello', { pack })
    expect((await server.getCalls('hello', { pack })).count).toBe(0)

    // The pack's own state namespace, not the local state.
    const hello = async () => {
      const res = await fetch(`http://127.0.0.1:${servedPort}/p/hello`)
      return { status: res.status, body: await res.text() }
    }
    await server.setState({ mode: '-on' }, { pack })
    expect(await hello()).toEqual({ status: 200, body: 'from-pack-on' })
    expect(await server.getState({ pack })).toEqual({ mode: '-on' })
    expect(await server.getState()).not.toHaveProperty('mode')

    // The pack's scenario: not found as a local one, activated with the pack.
    await expect(server.activateScenario('down')).rejects.toThrow()
    await server.activateScenario('down', { pack })
    expect(await hello()).toEqual({ status: 503, body: 'pack-down' })
    const down = await server.getScenario('down', { pack })
    expect(down.patches[0]?.body).toBe('pack-down')
    await server.deactivateScenario('down', { pack })
    expect(await hello()).toEqual({ status: 200, body: 'from-pack-on' })

    await server.deleteState('mode', { pack })
    expect(await hello()).toEqual({ status: 200, body: 'from-pack' })
  }, 60_000)
})
