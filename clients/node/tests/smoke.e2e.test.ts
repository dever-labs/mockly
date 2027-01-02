// Smoke test of the driver against a real mockly binary (the unit tests use
// clients/fake-mockly): start, add a mock, hit it, read its calls, activate a
// scenario, set and clear a fault, reset and stop. Needs MOCKLY_BINARY (go
// build -o /tmp/mockly ./cmd/mockly from the repo root); skipped without it,
// a failure on CI:
//
//   MOCKLY_BINARY=/tmp/mockly npx vitest run tests/smoke.e2e.test.ts
import { describe, it, expect, beforeAll, afterAll } from 'vitest'
import { MocklyServer } from '../src/index.js'
import { realBinary } from './realBinary.js'

const BIN = realBinary('MOCKLY_BINARY')

describe.skipIf(!BIN)('real mockly binary', () => {
  let server: MocklyServer | undefined
  const saved = process.env.MOCKLY_BINARY_PATH

  beforeAll(() => {
    process.env.MOCKLY_BINARY_PATH = BIN
  })

  afterAll(async () => {
    await server?.stop()
    if (saved === undefined) delete process.env.MOCKLY_BINARY_PATH
    else process.env.MOCKLY_BINARY_PATH = saved
  })

  const hit = async (path: string) => {
    const res = await fetch(`${server!.httpBase}${path}`)
    return { status: res.status, body: await res.text() }
  }

  it('drives a mockly server through the management API', async () => {
    server = await MocklyServer.create({
      scenarios: [{ id: 'from-config', name: 'From config', patches: [{ mock_id: 'hello', status: 201, body: 'configured' }] }],
    })

    await server.addMock({ id: 'hello', request: { method: 'GET', path: '/hello' }, response: { status: 200, body: 'hi' } })
    expect(await hit('/hello')).toEqual({ status: 200, body: 'hi' })

    const calls = await server.getCalls('hello')
    expect(calls.count).toBe(1)
    expect(calls.calls[0].path).toBe('/hello')
    const waited = server.waitForCalls('hello', 2, '5s')
    await hit('/hello')
    expect((await waited).count).toBeGreaterThanOrEqual(2)

    // A scenario from the generated config, and one created through the API.
    await server.activateScenario('from-config')
    expect(await hit('/hello')).toEqual({ status: 201, body: 'configured' })
    await server.deactivateScenario('from-config')
    await server.createScenario({ id: 'down', name: 'Down', patches: [{ mock_id: 'hello', status: 503, body: 'down' }] })
    await server.activateScenario('down')
    expect(await hit('/hello')).toEqual({ status: 503, body: 'down' })
    expect((await server.listActiveScenarios()).active).toEqual(['down'])
    await server.deactivateScenario('down')

    await server.setFault({ enabled: true, status: 502 })
    expect((await hit('/hello')).status).toBe(502)
    await server.clearFault()
    expect(await hit('/hello')).toEqual({ status: 200, body: 'hi' })

    await server.reset()
    expect((await server.listMocks()).map((m) => m.id)).not.toContain('hello')

    const apiBase = server.apiBase
    await server.stop()
    await expect(fetch(`${apiBase}/api/protocols`)).rejects.toThrow()
  })
})
