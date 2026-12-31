import { describe, it, expect, beforeEach, afterEach } from 'vitest'
import { chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from 'fs'
import { tmpdir } from 'os'
import { dirname, join } from 'path'
import { fileURLToPath } from 'url'
import { MocklyServer, registryTokenEnvVar } from '../src/index.js'

// The fake mockly (tests/fixtures/fake_mockly.py) records how it was started
// to record.json beside itself, writes the content of write-lock (if any) as
// the new mockly.lock, and serves /api/protocols.
const FAKE = join(dirname(fileURLToPath(import.meta.url)), 'fixtures', 'fake_mockly.py')

interface FakeRecord {
  args: string[]
  config: string
  lock_before: string | null
  token_env: Record<string, string>
}

describe.skipIf(process.platform === 'win32')('starting with packs', () => {
  let dir: string
  let server: MocklyServer | undefined

  beforeEach(() => {
    dir = mkdtempSync(join(tmpdir(), 'mockly-node-packs-test-'))
    const bin = join(dir, 'mockly')
    copyFileSync(FAKE, bin)
    chmodSync(bin, 0o755)
    process.env.MOCKLY_BINARY_PATH = bin
  })

  afterEach(async () => {
    await server?.stop()
    server = undefined
    delete process.env.MOCKLY_BINARY_PATH
    rmSync(dir, { recursive: true, force: true })
  })

  const record = (): FakeRecord => JSON.parse(readFileSync(join(dir, 'record.json'), 'utf-8'))

  it('writes packs to the config and passes no pack flags by default', async () => {
    server = await MocklyServer.create({ packs: ['localhost:5000/acme/pay:^1.0.0', "team/o'neil"] })
    const rec = record()
    expect(rec.config).toContain('packs:\n  - ref: localhost:5000/acme/pay:^1.0.0\n')
    expect(rec.config).toContain("ref: team/o'neil")
    expect(rec.args).not.toContain('--frozen-lockfile')
    expect(rec.args).not.toContain('--offline')
    expect(rec.args).not.toContain('--deny-yanked')
  })

  it('writes pack entries with their remaps and allow list', async () => {
    server = await MocklyServer.create({
      packs: ['a/plain:1.0.0', { ref: 'localhost:5000/acme/hooks:1.0.0', portOffset: 100, pathPrefix: '/hooks', allow: ['webhooks', 'local-network'] }],
    })
    expect(record().config).toContain(
      'packs:\n  - ref: a/plain:1.0.0\n  - ref: localhost:5000/acme/hooks:1.0.0\n    path_prefix: /hooks\n    port_offset: 100\n    allow:\n      - webhooks\n      - local-network\n',
    )
  })

  it('rejects an invalid pack entry before starting', async () => {
    await expect(MocklyServer.create({ packs: [{ ref: 'a/b', portOffset: 70000 }] })).rejects.toThrow('port_offset 70000')
    expect(existsSync(join(dir, 'record.json'))).toBe(false)
  })

  it('has no packs: block without packs', async () => {
    server = await MocklyServer.create()
    expect(record().config).not.toContain('packs:')
  })

  it('passes --frozen-lockfile and --offline', async () => {
    server = await MocklyServer.create({ packs: ['a/b:1.0.0'], frozenLockfile: true, offline: true })
    expect(record().args).toEqual(expect.arrayContaining(['--frozen-lockfile', '--offline']))
    expect(record().args).not.toContain('--deny-yanked')
  })

  it('passes --deny-yanked', async () => {
    server = await MocklyServer.create({ packs: ['a/b:1.0.0'], denyYanked: true })
    expect(record().args).toContain('--deny-yanked')
  })

  it('rejects denyYanked with offline before starting', async () => {
    for (const start of [MocklyServer.create, MocklyServer.ensure]) {
      await expect(start({ packs: ['a/b:1.0.0'], offline: true, denyYanked: true }))
        .rejects.toThrow("can't be combined with offline")
    }
    expect(existsSync(join(dir, 'record.json'))).toBe(false)
  })

  it('honours startupTimeoutMs', async () => {
    writeFileSync(join(dir, 'hang'), '')
    const t = Date.now()
    await expect(MocklyServer.create({ startupTimeoutMs: 300 })).rejects.toThrow(/300ms/)
    expect(Date.now() - t).toBeLessThan(5_000)
  })

  it('rejects a non-positive startupTimeoutMs before starting', async () => {
    for (const ms of [0, -1, Number.NaN]) {
      await expect(MocklyServer.create({ startupTimeoutMs: ms })).rejects.toThrow('startupTimeoutMs must be positive')
    }
    expect(existsSync(join(dir, 'record.json'))).toBe(false)
  })

  it('rejects a lockFile that does not exist unless updateLock is set', async () => {
    const lock = join(dir, 'missing.lock')
    for (const start of [MocklyServer.create, MocklyServer.ensure]) {
      await expect(start({ packs: ['a/b:1.0.0'], lockFile: lock }))
        .rejects.toThrow(`lockFile ${lock} does not exist`)
    }
    expect(existsSync(join(dir, 'record.json'))).toBe(false)
  })

  it('rejects updateLock without a lockFile', async () => {
    await expect(MocklyServer.create({ packs: ['a/b:1.0.0'], updateLock: true }))
      .rejects.toThrow('updateLock needs a lockFile')
  })

  it('removes its temporary lock when the write-back fails', async () => {
    const lock = join(dir, 'lock-is-a-dir')
    mkdirSync(lock) // renaming a file onto a directory fails
    writeFileSync(join(dir, 'write-lock'), 'version: 1\nnew\nend: true\n')
    await expect(MocklyServer.create({ packs: ['a/b:1.0.0'], lockFile: lock, updateLock: true })).rejects.toThrow()
    expect(readdirSync(dir).filter((f) => f.startsWith('.mockly.lock-'))).toEqual([])
  })

  it('copies the lock in and does not write it back by default', async () => {
    const lock = join(dir, 'project.lock')
    writeFileSync(lock, 'version: 1\nend: true\n')
    writeFileSync(join(dir, 'write-lock'), 'version: 1\nchanged\nend: true\n')
    server = await MocklyServer.create({ packs: ['a/b:1.0.0'], lockFile: lock })
    expect(record().lock_before).toBe('version: 1\nend: true\n')
    expect(readFileSync(lock, 'utf-8')).toBe('version: 1\nend: true\n')
  })

  it('writes a new lock back with updateLock', async () => {
    const lock = join(dir, 'project.lock') // does not exist yet
    writeFileSync(join(dir, 'write-lock'), 'version: 1\nnew\nend: true\n')
    server = await MocklyServer.create({ packs: ['a/b:1.0.0'], lockFile: lock, updateLock: true })
    expect(record().lock_before).toBeNull()
    expect(readFileSync(lock, 'utf-8')).toBe('version: 1\nnew\nend: true\n')
  })

  it('removes the generated config directory once started', async () => {
    server = await MocklyServer.create()
    const cfg = record().args[2]
    expect(cfg.endsWith('mockly.yaml')).toBe(true)
    expect(dirname(cfg)).not.toBe(tmpdir())
    expect(existsSync(dirname(cfg))).toBe(false)
  })

  it('sets registry tokens on the child process only', async () => {
    server = await MocklyServer.create({
      registryTokens: { 'localhost:5055': 'tok-a', 'mockly-packs.dever.dk': 'tok-b' },
    })
    const rec = record()
    expect(rec.token_env).toEqual({
      MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055: 'tok-a',
      MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK: 'tok-b',
    })
    expect(process.env.MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055).toBeUndefined()
    expect(rec.args.join(' ') + rec.config).not.toContain('tok-')
  })

  it('fails fast when mockly exits, without the token in the error', async () => {
    writeFileSync(join(dir, 'fail'), 'Error: pack: mockly.lock is missing')
    const err = await MocklyServer.create({
      packs: ['a/b:1.0.0'], frozenLockfile: true, registryTokens: { 'localhost:5055': 's3cr3t' },
    }).catch((e: Error) => e)
    expect(err).toBeInstanceOf(Error)
    expect((err as Error).message).toContain('mockly.lock is missing')
    expect((err as Error).message).not.toContain('s3cr3t')
  })

  it('rejects an invalid registry host naming the host, not the token', async () => {
    const err = await MocklyServer.create({ registryTokens: { 'bad host': 's3cr3t' } }).catch((e: Error) => e)
    expect((err as Error).message).toContain('bad host')
    expect((err as Error).message).not.toContain('s3cr3t')
  })
})

describe('registryTokenEnvVar', () => {
  it.each([
    ['mockly-packs.dever.dk', 'MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK'],
    ['mockly-registry.acme.internal:5000', 'MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000'],
    ['localhost:5055', 'MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055'],
    ['LocalHost.:05055', 'MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055'],
    ['packs-acme.com', 'MOCKLY_REGISTRY_TOKEN_PACKS__ACME_COM'],
    ['127.0.0.1:5000', 'MOCKLY_REGISTRY_TOKEN_127_0_0_1___5000'],
    ['[::1]:5000', 'MOCKLY_REGISTRY_TOKEN__00000000000000000000000000000001___5000'],
    ['[2001:db8::ffff:1.2.3.4]', 'MOCKLY_REGISTRY_TOKEN__20010DB8000000000000FFFF01020304'],
  ])('%s → %s', (host, want) => {
    expect(registryTokenEnvVar(host)).toBe(want)
  })

  it.each(['', 'bad host', '-x.com', 'x.com:', 'x.com:0', 'x.com:70000', '[::1', '[1.2.3.4]', 'a_b.com'])(
    'rejects %j', (host) => {
      expect(() => registryTokenEnvVar(host)).toThrow(/invalid registry host/)
    })
})
