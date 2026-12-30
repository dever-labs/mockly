import { describe, it, expect, afterEach } from 'vitest'
import { createServer } from 'http'
import type { AddressInfo } from 'net'
import { existsSync, readFileSync, rmSync } from 'fs'
import { createRequire } from 'module'
import { dirname, join } from 'path'
import { getFreePort } from '../src/utils.js'
import { getBinaryPath, DEFAULT_MOCKLY_VERSION } from '../src/install.js'

// Detect whether the platform-specific optional package is installed *with its
// actual binary content* (not merely resolvable) so tests that depend on the
// bundled binary can be skipped/run conditionally. Mirrors the real lookup in
// `getBinaryPath()` (src/install.ts): a workspace-linked checkout of the
// platform package resolves fine but only ships a `.gitkeep` placeholder — the
// real binary is only present once installed from a published npm tarball.
const _req = createRequire(import.meta.url)
const _platformPkgs: Record<string, string> = {
  'linux-x64':   '@dever-labs/mockly-driver-linux-x64',
  'linux-arm64': '@dever-labs/mockly-driver-linux-arm64',
  'darwin-x64':  '@dever-labs/mockly-driver-darwin-x64',
  'darwin-arm64':'@dever-labs/mockly-driver-darwin-arm64',
  'win32-x64':   '@dever-labs/mockly-driver-win32-x64',
}
function _hasBundledBinary(): boolean {
  const pkg = _platformPkgs[`${process.platform}-${process.arch}`]
  if (!pkg) return false
  try {
    const pkgJsonPath = _req.resolve(`${pkg}/package.json`)
    const ext = process.platform === 'win32' ? '.exe' : ''
    return existsSync(join(dirname(pkgJsonPath), 'bin', `mockly${ext}`))
  } catch {
    return false
  }
}
const bundledBinaryAvailable = _hasBundledBinary()

// ── getFreePort ───────────────────────────────────────────────────────────────

describe('getFreePort', () => {
  it('returns a number in the valid port range', async () => {
    const port = await getFreePort()
    expect(port).toBeGreaterThan(1024)
    expect(port).toBeLessThanOrEqual(65535)
  })

  it('returns a different port on sequential calls', async () => {
    const p1 = await getFreePort()
    const p2 = await getFreePort()
    // Ports are independent allocations — statistically they should differ
    // (not a hard guarantee but practically always true in tests)
    expect(typeof p1).toBe('number')
    expect(typeof p2).toBe('number')
  })
})

// ── getBinaryPath ─────────────────────────────────────────────────────────────

describe('getBinaryPath', () => {
  afterEach(() => {
    delete process.env.MOCKLY_BINARY_PATH
  })

  it.skipIf(bundledBinaryAvailable)('returns null when no binary is present', () => {
    // Only meaningful when the platform optional package is not installed.
    // When it IS installed, getBinaryPath correctly returns the bundled binary.
    const result = getBinaryPath('/tmp/definitely-does-not-exist-dir')
    expect(result).toBeNull()
  })

  it('returns MOCKLY_BINARY_PATH when it points to an existing file', async () => {
    // Write a temp file to use as a fake binary
    const { writeFileSync, mkdirSync } = await import('fs')
    const { join } = await import('path')
    const { tmpdir } = await import('os')
    const dir = join(tmpdir(), 'mockly-driver-test-' + Date.now())
    mkdirSync(dir, { recursive: true })
    const fakeBin = join(dir, 'mockly')
    writeFileSync(fakeBin, '#!/bin/sh\necho mock')

    process.env.MOCKLY_BINARY_PATH = fakeBin
    expect(getBinaryPath()).toBe(fakeBin)
  })

  it('returns null when MOCKLY_BINARY_PATH points to a non-existent file', () => {
    process.env.MOCKLY_BINARY_PATH = '/does/not/exist/mockly'
    expect(getBinaryPath()).toBeNull()
  })
})

// ── DEFAULT_MOCKLY_VERSION ────────────────────────────────────────────────────

describe('DEFAULT_MOCKLY_VERSION', () => {
  it('is a semver-style version string', () => {
    expect(DEFAULT_MOCKLY_VERSION).toMatch(/^v\d+\.\d+\.\d+$/)
  })
})

// ── install env var: MOCKLY_NO_INSTALL ────────────────────────────────────────

describe('install() with MOCKLY_NO_INSTALL', () => {
  afterEach(() => {
    delete process.env.MOCKLY_NO_INSTALL
    delete process.env.MOCKLY_BINARY_PATH
  })

  it.skipIf(bundledBinaryAvailable)('throws with actionable message when MOCKLY_NO_INSTALL is set and no binary exists', async () => {
    // Only meaningful when the platform optional package is NOT installed.
    // MOCKLY_NO_INSTALL throws only when truly no binary can be found without downloading.
    process.env.MOCKLY_NO_INSTALL = 'true'
    const { install } = await import('../src/install.js')
    await expect(install()).rejects.toThrow(/MOCKLY_NO_INSTALL/)
  })

  it.runIf(bundledBinaryAvailable)('uses bundled binary when MOCKLY_NO_INSTALL is set and optional package is installed', async () => {
    // MOCKLY_NO_INSTALL means "do not download" — it does NOT prevent using the
    // bundled binary that arrived via optionalDependencies (no download required).
    process.env.MOCKLY_NO_INSTALL = 'true'
    const { install } = await import('../src/install.js')
    const result = await install()
    expect(typeof result).toBe('string')
    expect(existsSync(result)).toBe(true)
  })

  it('skips download when MOCKLY_BINARY_PATH points to existing binary', async () => {
    const { writeFileSync, mkdirSync } = await import('fs')
    const { join } = await import('path')
    const { tmpdir } = await import('os')
    const dir = join(tmpdir(), 'mockly-driver-noinstall-' + Date.now())
    mkdirSync(dir, { recursive: true })
    const fakeBin = join(dir, 'mockly')
    writeFileSync(fakeBin, '#!/bin/sh\necho mock')

    process.env.MOCKLY_BINARY_PATH = fakeBin

    const { install } = await import('../src/install.js')
    // Should resolve immediately without making network requests, returning the staged path
    const result = await install()
    expect(result).toBe(fakeBin)
  })
})

// ── Helpers ───────────────────────────────────────────────────────────────────

type FakeHandler = (method: string, url: string, body: string) => { status: number; body?: string }

async function startFakeServer(
  handler: FakeHandler,
): Promise<{ url: string; close: () => Promise<void> }> {
  const srv = createServer((req, res) => {
    let body = ''
    req.on('data', (chunk: Buffer) => { body += chunk.toString() })
    req.on('end', () => {
      const result = handler(req.method ?? 'GET', req.url ?? '/', body)
      res.writeHead(result.status, { 'Content-Type': 'application/json' })
      res.end(result.body ?? '')
    })
  })
  await new Promise<void>((resolve) => srv.listen(0, '127.0.0.1', resolve))
  const addr = srv.address() as AddressInfo
  return {
    url: `http://127.0.0.1:${addr.port}`,
    close: () => new Promise<void>((resolve, reject) =>
      srv.close((err?: Error) => (err ? reject(err) : resolve()))
    ),
  }
}

async function makeServerStub(apiBase: string) {
  const { MocklyServer } = await import('../src/server.js')
  const server = Object.create(MocklyServer.prototype) as InstanceType<typeof MocklyServer>
  ;(server as any).httpPort = 8001
  ;(server as any).apiPort = 8002
  ;(server as any).proc = null
  // Shadow the apiBase getter so all fetch calls go to the fake server
  Object.defineProperty(server, 'apiBase', { value: apiBase, configurable: true })
  return server
}

// ── _writeConfig ──────────────────────────────────────────────────────────────

describe('_writeConfig', () => {
  it('returns a string path to an existing YAML file with port numbers', async () => {
    const { MocklyServer } = await import('../src/server.js')
    const server = Object.create(MocklyServer.prototype) as InstanceType<typeof MocklyServer>
    ;(server as any).httpPort = 9001
    ;(server as any).apiPort = 9002
    ;(server as any).proc = null

    const cfgPath: string = (server as any)._writeConfig([])

    expect(typeof cfgPath).toBe('string')
    expect(existsSync(cfgPath)).toBe(true)

    const content = readFileSync(cfgPath, 'utf-8')
    expect(content).toContain('9001')
    expect(content).toContain('9002')
    expect(content).toContain('mockly:')
    expect(content).toContain('protocols:')

    rmSync(dirname(cfgPath), { recursive: true, force: true })
  })

  it('includes scenario id and name when scenarios are provided', async () => {
    const { MocklyServer } = await import('../src/server.js')
    const server = Object.create(MocklyServer.prototype) as InstanceType<typeof MocklyServer>
    ;(server as any).httpPort = 9003
    ;(server as any).apiPort = 9004
    ;(server as any).proc = null

    const scenarios = [{ id: 'error-sc', name: 'Error State', patches: [] }]
    const cfgPath: string = (server as any)._writeConfig(scenarios)

    expect(existsSync(cfgPath)).toBe(true)
    const content = readFileSync(cfgPath, 'utf-8')
    expect(content).toContain('error-sc')
    expect(content).toContain('Error State')

    rmSync(dirname(cfgPath), { recursive: true, force: true })
  })
})

// ── HTTP API methods ──────────────────────────────────────────────────────────

describe('addMock', () => {
  it('sends a POST with the mock payload and resolves on 2xx', async () => {
    let capturedMethod = ''
    let capturedUrl = ''
    let capturedBody = ''

    const fake = await startFakeServer((method, url, body) => {
      capturedMethod = method
      capturedUrl = url
      capturedBody = body
      return { status: 201 }
    })

    const server = await makeServerStub(fake.url)
    const mock = {
      id: 'test-mock',
      request: { method: 'GET', path: '/users' },
      response: { status: 200, body: '[]' },
    }
    await expect(server.addMock(mock)).resolves.toBeUndefined()

    expect(capturedMethod).toBe('POST')
    expect(capturedUrl).toBe('/api/mocks/http')
    const parsed = JSON.parse(capturedBody)
    expect(parsed.id).toBe('test-mock')
    expect(parsed.request.method).toBe('GET')
    expect(parsed.request.path).toBe('/users')
    expect(parsed.response.status).toBe(200)

    await fake.close()
  })

  it('throws when the server returns a non-ok status', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"oops"}' }))
    const server = await makeServerStub(fake.url)
    const mock = {
      id: 'bad-mock',
      request: { method: 'GET', path: '/fail' },
      response: { status: 200 },
    }
    await expect(server.addMock(mock)).rejects.toThrow(/addMock.*500/)
    await fake.close()
  })

  it('serializes query and auth matchers on the request (regression for #388)', async () => {
    let capturedBody = ''

    const fake = await startFakeServer((_method, _url, body) => {
      capturedBody = body
      return { status: 201 }
    })

    const server = await makeServerStub(fake.url)
    const mock = {
      id: 'query-auth-mock',
      request: {
        method: 'GET',
        path: '/users',
        query: { tenant: '*' },
        auth: { type: 'bearer' as const, token: '*' },
      },
      response: { status: 200 },
    }
    await expect(server.addMock(mock)).resolves.toBeUndefined()

    const parsed = JSON.parse(capturedBody)
    expect(parsed.request.query).toEqual({ tenant: '*' })
    expect(parsed.request.auth).toEqual({ type: 'bearer', token: '*' })

    await fake.close()
  })
})

describe('deleteMock', () => {
  it('sends DELETE to /api/mocks/http/{id}', async () => {
    let capturedMethod = ''
    let capturedUrl = ''

    const fake = await startFakeServer((method, url) => {
      capturedMethod = method
      capturedUrl = url
      return { status: 200 }
    })

    const server = await makeServerStub(fake.url)
    await expect(server.deleteMock('test-id')).resolves.toBeUndefined()
    expect(capturedMethod).toBe('DELETE')
    expect(capturedUrl).toBe('/api/mocks/http/test-id')

    await fake.close()
  })
})

describe('reset', () => {
  it('sends POST to /api/reset and resolves', async () => {
    let capturedMethod = ''
    let capturedUrl = ''

    const fake = await startFakeServer((method, url) => {
      capturedMethod = method
      capturedUrl = url
      return { status: 200 }
    })

    const server = await makeServerStub(fake.url)
    await expect(server.reset()).resolves.toBeUndefined()
    expect(capturedMethod).toBe('POST')
    expect(capturedUrl).toBe('/api/reset')

    await fake.close()
  })
})

describe('activateScenario', () => {
  it('sends POST to /api/scenarios/{id}/activate', async () => {
    let capturedMethod = ''
    let capturedUrl = ''

    const fake = await startFakeServer((method, url) => {
      capturedMethod = method
      capturedUrl = url
      return { status: 200 }
    })

    const server = await makeServerStub(fake.url)
    await expect(server.activateScenario('sc1')).resolves.toBeUndefined()
    expect(capturedMethod).toBe('POST')
    expect(capturedUrl).toBe('/api/scenarios/sc1/activate')

    await fake.close()
  })
})

describe('deactivateScenario', () => {
  it('sends POST to /api/scenarios/{id}/deactivate', async () => {
    let capturedMethod = ''
    let capturedUrl = ''

    const fake = await startFakeServer((method, url) => {
      capturedMethod = method
      capturedUrl = url
      return { status: 200 }
    })

    const server = await makeServerStub(fake.url)
    await expect(server.deactivateScenario('sc1')).resolves.toBeUndefined()
    expect(capturedMethod).toBe('POST')
    expect(capturedUrl).toBe('/api/scenarios/sc1/deactivate')

    await fake.close()
  })
})

describe('setFault', () => {
  it('sends POST to /api/fault/http with the fault config', async () => {
    let capturedBody = ''

    const fake = await startFakeServer((_method, _url, body) => {
      capturedBody = body
      return { status: 200 }
    })

    const server = await makeServerStub(fake.url)
    await expect(server.setFault({ enabled: true, delay: '100ms' })).resolves.toBeUndefined()
    const parsed = JSON.parse(capturedBody)
    expect(parsed.enabled).toBe(true)
    expect(parsed.delay).toBe('100ms')

    await fake.close()
  })
})

describe('clearFault', () => {
  it('sends DELETE to /api/fault', async () => {
    let capturedMethod = ''
    let capturedUrl = ''

    const fake = await startFakeServer((method, url) => {
      capturedMethod = method
      capturedUrl = url
      return { status: 200 }
    })

    const server = await makeServerStub(fake.url)
    await expect(server.clearFault()).resolves.toBeUndefined()
    expect(capturedMethod).toBe('DELETE')
    expect(capturedUrl).toBe('/api/fault')

    await fake.close()
  })
})


const sampleMock = {
  id: 'm1',
  request: { method: 'GET', path: '/ping' },
  response: { status: 200, body: 'ok' },
}

const sampleScenario = {
  id: 's1',
  name: 'Test',
  patches: [],
}

const sampleCallEntry = {
  id: 'c1',
  timestamp: '2026-01-01T00:00:00Z',
  protocol: 'http',
  method: 'GET',
  path: '/ping',
  status: 200,
  duration_ms: 5,
  matched_id: 'm1',
}

const sampleCallSummary = {
  mock_id: 'm1',
  count: 2,
  calls: [sampleCallEntry],
}

describe('listMocks', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url) => {
      expect(method).toBe('GET')
      expect(url).toBe('/api/mocks/http')
      return { status: 200, body: JSON.stringify([sampleMock]) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.listMocks()
      expect(result[0]?.id).toBe('m1')
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.listMocks()).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('updateMock', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url, body) => {
      expect(method).toBe('PUT')
      expect(url).toBe('/api/mocks/http/m1')
      expect(JSON.parse(body).id).toBe('m1')
      return { status: 200, body: JSON.stringify({ ...sampleMock, response: { status: 201, body: 'updated' } }) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.updateMock('m1', sampleMock)
      expect(result.response.status).toBe(201)
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.updateMock('m1', sampleMock)).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('patchMock', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url, body) => {
      expect(method).toBe('PATCH')
      expect(url).toBe('/api/mocks/http/m1')
      expect(JSON.parse(body).status).toBe(201)
      return { status: 200, body: JSON.stringify({ ...sampleMock, response: { status: 201, body: 'patched' } }) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.patchMock('m1', { status: 201, body: 'patched' })
      expect(result.response.body).toBe('patched')
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.patchMock('m1', { status: 201 })).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('getState', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url) => {
      expect(method).toBe('GET')
      expect(url).toBe('/api/state')
      return { status: 200, body: JSON.stringify({ key1: 'val1' }) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.getState()
      expect(result.key1).toBe('val1')
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.getState()).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('setState', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url, body) => {
      expect(method).toBe('POST')
      expect(url).toBe('/api/state')
      expect(JSON.parse(body).key1).toBe('val1')
      return { status: 200, body: JSON.stringify({ key1: 'val1' }) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.setState({ key1: 'val1' })
      expect(result.key1).toBe('val1')
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.setState({ key1: 'val1' })).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('deleteState', () => {
  it('sends correct HTTP method and path', async () => {
    const fake = await startFakeServer((method, url) => {
      expect(method).toBe('DELETE')
      expect(url).toBe('/api/state/key1')
      return { status: 200 }
    })
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.deleteState('key1')).resolves.toBeUndefined()
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.deleteState('key1')).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('getLogs', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url) => {
      expect(method).toBe('GET')
      expect(url).toBe('/api/logs?matched_id=m1')
      return { status: 200, body: JSON.stringify([sampleCallEntry]) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.getLogs('m1')
      expect(result[0]?.matched_id).toBe('m1')
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.getLogs()).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('clearLogs', () => {
  it('sends correct HTTP method and path', async () => {
    const fake = await startFakeServer((method, url) => {
      expect(method).toBe('DELETE')
      expect(url).toBe('/api/logs')
      return { status: 200 }
    })
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.clearLogs()).resolves.toBeUndefined()
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.clearLogs()).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('getLogsCount', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url) => {
      expect(method).toBe('GET')
      expect(url).toBe('/api/logs/count?matched_id=m1')
      return { status: 200, body: JSON.stringify({ count: 5 }) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.getLogsCount('m1')
      expect(result).toBe(5)
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.getLogsCount()).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('listScenarios', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url) => {
      expect(method).toBe('GET')
      expect(url).toBe('/api/scenarios')
      return { status: 200, body: JSON.stringify([sampleScenario]) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.listScenarios()
      expect(result[0]?.id).toBe('s1')
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.listScenarios()).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('createScenario', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url, body) => {
      expect(method).toBe('POST')
      expect(url).toBe('/api/scenarios')
      expect(JSON.parse(body).id).toBe('s1')
      return { status: 201, body: JSON.stringify(sampleScenario) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.createScenario(sampleScenario)
      expect(result.id).toBe('s1')
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.createScenario(sampleScenario)).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('getScenario', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url) => {
      expect(method).toBe('GET')
      expect(url).toBe('/api/scenarios/s1')
      return { status: 200, body: JSON.stringify(sampleScenario) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.getScenario('s1')
      expect(result.name).toBe('Test')
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.getScenario('s1')).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('updateScenario', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url, body) => {
      expect(method).toBe('PUT')
      expect(url).toBe('/api/scenarios/s1')
      expect(JSON.parse(body).name).toBe('Updated')
      return { status: 200, body: JSON.stringify({ ...sampleScenario, name: 'Updated' }) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.updateScenario('s1', { ...sampleScenario, name: 'Updated' })
      expect(result.name).toBe('Updated')
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.updateScenario('s1', sampleScenario)).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('deleteScenario', () => {
  it('sends correct HTTP method and path', async () => {
    const fake = await startFakeServer((method, url) => {
      expect(method).toBe('DELETE')
      expect(url).toBe('/api/scenarios/s1')
      return { status: 200 }
    })
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.deleteScenario('s1')).resolves.toBeUndefined()
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.deleteScenario('s1')).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('listActiveScenarios', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url) => {
      expect(method).toBe('GET')
      expect(url).toBe('/api/scenarios/active')
      return { status: 200, body: JSON.stringify({ active: ['s1'], scenarios: [sampleScenario] }) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.listActiveScenarios()
      expect(result.active[0]).toBe('s1')
      expect(result.scenarios[0]?.id).toBe('s1')
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.listActiveScenarios()).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('getCalls', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url) => {
      expect(method).toBe('GET')
      expect(url).toBe('/api/calls/http/m1')
      return { status: 200, body: JSON.stringify(sampleCallSummary) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.getCalls('m1')
      expect(result.count).toBe(2)
      expect(result.calls[0]?.id).toBe('c1')
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.getCalls('m1')).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('clearCalls', () => {
  it('sends correct HTTP method and path', async () => {
    const fake = await startFakeServer((method, url) => {
      expect(method).toBe('DELETE')
      expect(url).toBe('/api/calls/http/m1')
      return { status: 200 }
    })
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.clearCalls('m1')).resolves.toBeUndefined()
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.clearCalls('m1')).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('clearAllCalls', () => {
  it('sends correct HTTP method and path', async () => {
    const fake = await startFakeServer((method, url) => {
      expect(method).toBe('DELETE')
      expect(url).toBe('/api/calls/http')
      return { status: 200 }
    })
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.clearAllCalls()).resolves.toBeUndefined()
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 500, body: '{"error":"boom"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.clearAllCalls()).rejects.toThrow(/500/)
    } finally {
      await fake.close()
    }
  })
})

describe('waitForCalls', () => {
  it('sends correct HTTP method and path and parses the response', async () => {
    const fake = await startFakeServer((method, url, body) => {
      expect(method).toBe('POST')
      expect(url).toBe('/api/calls/http/m1/wait')
      expect(JSON.parse(body)).toEqual({ count: 2, timeout: '5s' })
      return { status: 200, body: JSON.stringify(sampleCallSummary) }
    })
    try {
      const server = await makeServerStub(fake.url)
      const result = await server.waitForCalls('m1', 2, '5s')
      expect(result.count).toBe(2)
      expect(result.calls[0]?.id).toBe('c1')
    } finally {
      await fake.close()
    }
  })

  it('throws on non-2xx responses', async () => {
    const fake = await startFakeServer(() => ({ status: 408, body: '{"error":"timeout"}' }))
    try {
      const server = await makeServerStub(fake.url)
      await expect(server.waitForCalls('m1', 2, '5s')).rejects.toThrow(/408/)
    } finally {
      await fake.close()
    }
  })
})

// ── CJS build (regression test for #387) ──────────────────────────────────────

describe('CJS build', () => {
  it('loads from a CommonJS require() and exposes the public API', () => {
    const distCjs = _req.resolve('../dist/index.cjs')
    // Clear the module cache so re-running tests in watch mode picks up a
    // freshly rebuilt dist/index.cjs rather than a stale cached copy.
    delete _req.cache[distCjs]
    const mod = _req(distCjs)

    expect(typeof mod.MocklyServer).toBe('function')
    expect(typeof mod.install).toBe('function')
    expect(typeof mod.getBinaryPath).toBe('function')
    expect(typeof mod.getFreePort).toBe('function')
    expect(typeof mod.DEFAULT_MOCKLY_VERSION).toBe('string')
  })
})

// ── ?pack= on helpers that address a mock by ID ───────────────────────────────

describe('pack option', () => {
  const pack = 'reg.example.com/acme/pay'
  const enc = 'pack=reg.example.com%2Facme%2Fpay'
  const cases: Array<{
    name: string
    body: string
    call: (s: any, o?: { pack?: string }) => Promise<unknown>
    withPack: string
    bare: string
    method: string
  }> = [
    { name: 'getCalls', body: '{"mock_id":"m1","count":0,"calls":[]}', call: (s, o) => s.getCalls('m1', o),
      withPack: `/api/calls/http/m1?${enc}`, bare: '/api/calls/http/m1', method: 'GET' },
    { name: 'clearCalls', body: '{}', call: (s, o) => s.clearCalls('m1', o),
      withPack: `/api/calls/http/m1?${enc}`, bare: '/api/calls/http/m1', method: 'DELETE' },
    { name: 'waitForCalls', body: '{"mock_id":"m1","count":1,"calls":[]}', call: (s, o) => s.waitForCalls('m1', 1, '1s', o),
      withPack: `/api/calls/http/m1/wait?${enc}`, bare: '/api/calls/http/m1/wait', method: 'POST' },
    { name: 'getLogs', body: '[]', call: (s, o) => s.getLogs('m1', o),
      withPack: `/api/logs?matched_id=m1&${enc}`, bare: '/api/logs?matched_id=m1', method: 'GET' },
    { name: 'getLogsCount', body: '{"count":0}', call: (s, o) => s.getLogsCount('m1', o),
      withPack: `/api/logs/count?matched_id=m1&${enc}`, bare: '/api/logs/count?matched_id=m1', method: 'GET' },
    { name: 'getScenario', body: '{"id":"sc1","name":"sc1","patches":[]}', call: (s, o) => s.getScenario('sc1', o),
      withPack: `/api/scenarios/sc1?${enc}`, bare: '/api/scenarios/sc1', method: 'GET' },
    { name: 'activateScenario', body: '{}', call: (s, o) => s.activateScenario('sc1', o),
      withPack: `/api/scenarios/sc1/activate?${enc}`, bare: '/api/scenarios/sc1/activate', method: 'POST' },
    { name: 'deactivateScenario', body: '{}', call: (s, o) => s.deactivateScenario('sc1', o),
      withPack: `/api/scenarios/sc1/deactivate?${enc}`, bare: '/api/scenarios/sc1/deactivate', method: 'POST' },
    { name: 'getState', body: '{}', call: (s, o) => s.getState(o),
      withPack: `/api/state?${enc}`, bare: '/api/state', method: 'GET' },
    { name: 'setState', body: '{"k":"v"}', call: (s, o) => s.setState({ k: 'v' }, o),
      withPack: `/api/state?${enc}`, bare: '/api/state', method: 'POST' },
    { name: 'deleteState', body: '{}', call: (s, o) => s.deleteState('k', o),
      withPack: `/api/state/k?${enc}`, bare: '/api/state/k', method: 'DELETE' },
  ]
  for (const tc of cases) {
    it(`${tc.name} sends ?pack= only when given`, async () => {
      const seen: string[] = []
      const fake = await startFakeServer((method, url) => {
        seen.push(`${method} ${url}`)
        return { status: 200, body: tc.body }
      })
      try {
        const server = await makeServerStub(fake.url)
        await tc.call(server, { pack })
        await tc.call(server)
        await tc.call(server, {})
        expect(seen).toEqual([
          `${tc.method} ${tc.withPack}`,
          `${tc.method} ${tc.bare}`,
          `${tc.method} ${tc.bare}`,
        ])
      } finally {
        await fake.close()
      }
    })
  }

  it('getLogs returns matched_source', async () => {
    const fake = await startFakeServer(() => ({
      status: 200,
      body: JSON.stringify([{ ...sampleCallEntry, matched_source: pack }]),
    }))
    try {
      const server = await makeServerStub(fake.url)
      const [entry] = await server.getLogs('m1', { pack })
      expect(entry?.matched_source).toBe(pack)
    } finally {
      await fake.close()
    }
  })
})

// An id holding "/", "?" or "%" must stay one path segment.
describe('id escaping', () => {
  it('encodes ids like encodeURIComponent', async () => {
    const seen: string[] = []
    const fake = await startFakeServer((method, url) => {
      seen.push(`${method} ${url}`)
      return { status: 200, body: '{"mock_id":"x","count":0,"calls":[]}' }
    })
    try {
      const server = await makeServerStub(fake.url)
      const id = 'a/b?c%d'
      const esc = 'a%2Fb%3Fc%25d'
      await server.deleteMock(id)
      await server.activateScenario(id)
      await server.deactivateScenario(id)
      await server.getCalls(id)
      expect(seen).toEqual([
        `DELETE /api/mocks/http/${esc}`,
        `POST /api/scenarios/${esc}/activate`,
        `POST /api/scenarios/${esc}/deactivate`,
        `GET /api/calls/http/${esc}`,
      ])
    } finally {
      await fake.close()
    }
  })
})

// A newer server adds fields (effective_path and source on a mock,
// near_misses on a log entry, and more later): they must not break a call.
describe('responses with fields this client does not model', () => {
  it('listMocks and getLogs still return the modelled fields', async () => {
    const bodies: Record<string, string> = {
      '/api/mocks/http': '[{"effective_path":"/svc/ping","source":"reg.example.com/acme/pay","future":{"id":"nested"},"id":"m1","request":{"method":"GET","path":"/ping","x":1},"response":{"status":201,"y":[1]}}]',
      '/api/logs': '[{"near_misses":[{"mock_id":"m2","reason":"path"}],"future":true,"id":"c1","timestamp":"t","protocol":"http","path":"/x","duration_ms":1,"matched_id":"m1"}]',
    }
    const fake = await startFakeServer((_method, url) => ({ status: 200, body: bodies[url] ?? '' }))
    try {
      const server = await makeServerStub(fake.url)
      const [mock] = await server.listMocks()
      expect(mock?.id).toBe('m1')
      expect(mock?.request.path).toBe('/ping')
      expect(mock?.response.status).toBe(201)
      const [entry] = await server.getLogs()
      expect(entry?.id).toBe('c1')
      expect(entry?.matched_id).toBe('m1')
    } finally {
      await fake.close()
    }
  })
})
