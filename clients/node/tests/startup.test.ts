// MocklyServer.create()'s retry on a port conflict, against the fake mockly
// (clients/fake-mockly, see tests/fakeMockly.ts): with a port-conflicts file holding N
// beside it, its first N starts fail with mockly's "address already in use",
// and every start appends its API port to attempts.
import { describe, it, expect, beforeEach, afterEach } from 'vitest'
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'fs'
import { tmpdir } from 'os'
import { join } from 'path'
import { MocklyServer } from '../src/index.js'
import { installFake, noFake } from './fakeMockly.js'
import { isPortConflict } from '../src/server.js'


describe('isPortConflict', () => {
  it.each([
    ['Error: http mock server listen :9000 (listener default): listen tcp :9000: bind: address already in use', true],
    ['EADDRINUSE :::9000', true],
    // What mockly prints on Windows.
    ['listen tcp :9000: bind: Only one usage of each socket address (protocol/network address/port) is normally permitted.', true],
    ['listen tcp :80: bind: permission denied', false],
    ['Mockly did not become ready on port 9000 within 15000ms', false],
  ])('%s → %s', (msg, want) => {
    expect(isPortConflict(msg)).toBe(want)
  })
})

describe.skipIf(noFake)('create() on a port conflict', () => {
  let dir: string
  let server: MocklyServer | undefined

  beforeEach(() => {
    dir = mkdtempSync(join(tmpdir(), 'mockly-node-startup-test-'))
    process.env.MOCKLY_BINARY_PATH = installFake(dir)
  })

  afterEach(async () => {
    await server?.stop()
    server = undefined
    delete process.env.MOCKLY_BINARY_PATH
    rmSync(dir, { recursive: true, force: true })
  })

  const attempts = () => readFileSync(join(dir, 'attempts'), 'utf-8').split(/\s+/).filter(Boolean)

  it('retries on fresh ports until the server starts', async () => {
    writeFileSync(join(dir, 'port-conflicts'), '2')
    server = await MocklyServer.create()
    const ports = attempts()
    expect(ports).toHaveLength(3)
    expect(new Set(ports).size).toBe(3)
    expect(ports[2]).toBe(String(server.apiPort))
    expect((await fetch(`${server.apiBase}/api/protocols`)).ok).toBe(true)
  })

  it('gives up after three attempts', async () => {
    writeFileSync(join(dir, 'port-conflicts'), '100')
    await expect(MocklyServer.create()).rejects.toThrow(/after 3 attempts[\s\S]*address already in use/)
    expect(attempts()).toHaveLength(3)
  })

  it('does not retry another failure', async () => {
    writeFileSync(join(dir, 'fail'), 'Error: loading config: boom')
    await expect(MocklyServer.create()).rejects.toThrow(/boom/)
    expect(attempts()).toHaveLength(1)
  })
})
