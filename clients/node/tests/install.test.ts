// install() against a fake release served from a local HTTP server.
import { describe, it, expect, beforeEach, afterEach } from 'vitest'
import { createHash } from 'crypto'
import { createServer, type Server, type ServerResponse } from 'http'
import type { AddressInfo } from 'net'
import { existsSync, mkdtempSync, readdirSync, readFileSync, rmSync, statSync } from 'fs'
import { tmpdir } from 'os'
import { join } from 'path'
import { assetName, checkRedirect, install, parseChecksum } from '../src/install.js'

describe('assetName', () => {
  // The names goreleaser gives the raw binaries (.goreleaser.yaml: archives
  // name_template "mockly-{{ .Os }}-{{ .Arch }}", formats: [binary]).
  it.each([
    ['linux', 'x64', 'mockly-linux-amd64'],
    ['linux', 'arm64', 'mockly-linux-arm64'],
    ['darwin', 'x64', 'mockly-darwin-amd64'],
    ['darwin', 'arm64', 'mockly-darwin-arm64'],
    ['win32', 'x64', 'mockly-windows-amd64.exe'],
    // No windows/arm64 build: Windows on Arm emulates x64.
    ['win32', 'arm64', 'mockly-windows-amd64.exe'],
  ])('%s/%s is %s', (platform, arch, want) => {
    expect(assetName(platform, arch)).toBe(want)
  })

  it.each([['win32', 'ia32'], ['freebsd', 'x64'], ['linux', 'ia32']])('%s/%s is unsupported', (platform, arch) => {
    expect(() => assetName(platform, arch)).toThrow(/Unsupported platform/)
  })
})

describe('parseChecksum', () => {
  const sum = (s: string) => createHash('sha256').update(s).digest('hex')

  it('finds the exact asset, not one sharing its prefix', () => {
    const listing = `${sum('deb')}  mockly-linux-amd64.deb\n${sum('x').toUpperCase()} *mockly-linux-amd64\r\n`
    expect(parseChecksum(listing, 'mockly-linux-amd64')).toBe(sum('x'))
    expect(parseChecksum(listing, 'mockly-linux')).toBeNull()
  })

  it('ignores a malformed sum', () => {
    expect(parseChecksum('abc  mockly-linux-amd64\n', 'mockly-linux-amd64')).toBeNull()
  })
})

describe('checkRedirect', () => {
  const saved = process.env.MOCKLY_ALLOW_INSECURE_DOWNLOAD
  afterEach(() => {
    if (saved === undefined) delete process.env.MOCKLY_ALLOW_INSECURE_DOWNLOAD
    else process.env.MOCKLY_ALLOW_INSECURE_DOWNLOAD = saved
  })

  it('refuses a hop that is not https unless MOCKLY_ALLOW_INSECURE_DOWNLOAD=1', () => {
    delete process.env.MOCKLY_ALLOW_INSECURE_DOWNLOAD
    expect(() => checkRedirect('https://github.com/a', 'https://objects.example.com/b', 0)).not.toThrow()
    expect(() => checkRedirect('https://github.com/a', 'http://objects.example.com/b', 0)).toThrow(/not https[\s\S]*MOCKLY_ALLOW_INSECURE_DOWNLOAD=1/)
    expect(() => checkRedirect('http://a/', 'http://b/', 0)).toThrow(/not https/)
    process.env.MOCKLY_ALLOW_INSECURE_DOWNLOAD = 'true' // only exactly 1 opts in
    expect(() => checkRedirect('https://github.com/a', 'http://objects.example.com/b', 0)).toThrow(/not https/)
    process.env.MOCKLY_ALLOW_INSECURE_DOWNLOAD = '1'
    expect(() => checkRedirect('https://github.com/a', 'http://objects.example.com/b', 0)).not.toThrow()
  })

  it('stops after 10 redirects', () => {
    expect(() => checkRedirect('https://a/', 'https://a/', 10)).toThrow(/10 redirects/)
  })
})

const ENV_KEYS = [
  'MOCKLY_ALLOW_INSECURE_DOWNLOAD', 'MOCKLY_BINARY_PATH', 'MOCKLY_NO_INSTALL', 'MOCKLY_VERSION', 'MOCKLY_DOWNLOAD_BASE_URL',
  'HTTPS_PROXY', 'https_proxy', 'npm_config_https_proxy', 'HTTP_PROXY', 'http_proxy', 'npm_config_proxy',
]

describe.skipIf(!['linux', 'darwin', 'win32'].includes(process.platform))('install() downloading a release', () => {
  const asset = (() => { try { return assetName(process.platform, process.arch) } catch { return '' } })()
  const binary = '#!/bin/sh\necho fake mockly\n'
  const sha = (s: string) => createHash('sha256').update(s).digest('hex')
  // A checksums.txt in goreleaser's format, with the .deb/.rpm entries that
  // share the binary's name prefix.
  const checksums = (body: string) => `${sha('deb')}  ${asset}.deb\n${sha(body)}  ${asset}\n${sha('rpm')}  ${asset}.rpm\n`

  let server: Server
  let base: string
  let dir: string
  let routes: Map<string, (res: ServerResponse) => void>
  let requested: string[]
  const saved: Record<string, string | undefined> = {}

  const serve = (files: Record<string, string>) => {
    for (const [path, body] of Object.entries(files)) routes.set(path, (res) => res.end(body))
  }

  beforeEach(async () => {
    for (const k of ENV_KEYS) { saved[k] = process.env[k]; delete process.env[k] }
    // The fake release is served over plain HTTP.
    process.env.MOCKLY_ALLOW_INSECURE_DOWNLOAD = '1'
    routes = new Map()
    requested = []
    server = createServer((req, res) => {
      requested.push(req.url ?? '')
      // A proxied request names the absolute URL; serve its path.
      const path = req.url?.startsWith('http://') ? new URL(req.url).pathname : req.url
      // Matched by comparison, not looked up by the request's path.
      const route = [...routes].find(([p]) => p === path)
      if (route) route[1](res)
      else { res.statusCode = 404; res.end('not found') }
    })
    await new Promise<void>((r) => server.listen(0, '127.0.0.1', r))
    base = `http://127.0.0.1:${(server.address() as AddressInfo).port}`
    dir = mkdtempSync(join(tmpdir(), 'mockly-node-install-test-'))
  })

  afterEach(async () => {
    for (const k of ENV_KEYS) { if (saved[k] === undefined) delete process.env[k]; else process.env[k] = saved[k] }
    server.closeAllConnections()
    await new Promise<void>((r) => server.close(() => r()))
    rmSync(dir, { recursive: true, force: true })
  })

  const binName = process.platform === 'win32' ? 'mockly.exe' : 'mockly'

  it('downloads, verifies, and makes the binary executable', async () => {
    serve({ [`/mirror/v1.2.3/${asset}`]: binary, '/mirror/v1.2.3/checksums.txt': checksums(binary) })
    // The env var applies when no baseUrl option is given; a trailing slash is fine.
    process.env.MOCKLY_DOWNLOAD_BASE_URL = `${base}/mirror/`
    const binDir = join(dir, 'bin')

    const got = await install({ version: 'v1.2.3', binDir, force: true })

    expect(got).toBe(join(binDir, binName))
    expect(readFileSync(got, 'utf-8')).toBe(binary)
    if (process.platform !== 'win32') expect(statSync(got).mode & 0o111).not.toBe(0)
    expect(readdirSync(binDir)).toEqual([binName]) // no leftover temporary file
    expect(requested).toEqual(['/mirror/v1.2.3/checksums.txt', `/mirror/v1.2.3/${asset}`])
  })

  it('refuses an http:// base URL without MOCKLY_ALLOW_INSECURE_DOWNLOAD=1', async () => {
    delete process.env.MOCKLY_ALLOW_INSECURE_DOWNLOAD
    serve({ [`/v1.2.3/${asset}`]: binary, '/v1.2.3/checksums.txt': checksums(binary) })
    const binDir = join(dir, 'bin')
    await expect(install({ version: 'v1.2.3', baseUrl: base, binDir, force: true }))
      .rejects.toThrow(/not https[\s\S]*MOCKLY_ALLOW_INSECURE_DOWNLOAD=1/)
    expect(requested).toEqual([])
    expect(existsSync(join(binDir, binName))).toBe(false)
  })

  it('fetches an http:// mirror through HTTP_PROXY', async () => {
    serve({ [`/v1.2.3/${asset}`]: binary, '/v1.2.3/checksums.txt': checksums(binary) })
    // The test server doubles as the proxy: it gets the absolute URLs.
    process.env.HTTP_PROXY = base
    const binDir = join(dir, 'bin')

    const got = await install({ version: 'v1.2.3', baseUrl: 'http://mirror.invalid', binDir, force: true })

    expect(readFileSync(got, 'utf-8')).toBe(binary)
    expect(requested).toEqual(['http://mirror.invalid/v1.2.3/checksums.txt', `http://mirror.invalid/v1.2.3/${asset}`])
  })

  const failures: Array<[string, () => void, RegExp]> = [
    ['the binary is not found', () => serve({ '/v1.2.3/checksums.txt': checksums(binary) }), /HTTP 404/],
    ['checksums.txt is not found', () => serve({ [`/v1.2.3/${asset}`]: binary }), /HTTP 404 from .*checksums\.txt/],
    ['checksums.txt does not list the asset', () => serve({
      [`/v1.2.3/${asset}`]: binary,
      '/v1.2.3/checksums.txt': `${sha(binary)}  mockly-plan9-amd64\n`,
    }), /has no sha256 for/],
    ['the checksum does not match', () => serve({
      [`/v1.2.3/${asset}`]: 'a tampered binary',
      '/v1.2.3/checksums.txt': checksums(binary),
    }), /checksum mismatch/],
    ['the download is truncated', () => {
      serve({ '/v1.2.3/checksums.txt': checksums(binary) })
      routes.set(`/v1.2.3/${asset}`, (res) => {
        // Promise the whole binary, send half, and hang up.
        res.writeHead(200, { 'Content-Length': String(binary.length) })
        res.write(binary.slice(0, binary.length / 2), () => res.destroy())
      })
      // Usually "the download was cut off before the end"; the client may
      // also see the reset before the body. Either way not a checksum error.
    }, /^downloading http:\/\/\S+\/v1\.2\.3\/mockly-\S+: /],
  ]

  it.each(failures)('fails when %s, leaving no binary', async (_name, setup, want) => {
    setup()
    const binDir = join(dir, 'bin')
    await expect(install({ version: 'v1.2.3', baseUrl: base, binDir, force: true })).rejects.toThrow(want)
    expect(existsSync(join(binDir, binName))).toBe(false)
    expect(existsSync(binDir) ? readdirSync(binDir) : []).toEqual([])
  })
})
