import http, { type IncomingMessage } from 'http'
import https from 'https'
import tls from 'tls'
import { createHash } from 'crypto'
import { createWriteStream, existsSync, mkdirSync, chmodSync, renameSync, rmSync } from 'fs'
import { join, resolve, dirname } from 'path'
import { createRequire } from 'module'

/** Version of the Mockly binary this package was tested against. */
export const DEFAULT_MOCKLY_VERSION = 'v0.18.0' // x-release-please-version

/** Default GitHub releases base URL. */
const GITHUB_BASE = 'https://github.com/dever-labs/mockly/releases/download'

export interface InstallOptions {
  /**
   * Mockly version to install.
   * @default process.env.MOCKLY_VERSION ?? DEFAULT_MOCKLY_VERSION
   */
  version?: string

  /**
   * Base URL for downloading release assets.
   *
   * Override this to route downloads through Artifactory or an internal mirror:
   * ```
   * MOCKLY_DOWNLOAD_BASE_URL=https://artifactory.company.com/artifactory/github-releases/dever-labs/mockly/releases/download
   * ```
   * The full download URL becomes `${baseUrl}/${version}/${assetName}`.
   *
   * @default process.env.MOCKLY_DOWNLOAD_BASE_URL ?? GitHub releases URL
   */
  baseUrl?: string

  /**
   * Directory to place the downloaded binary.
   * @default path.join(process.cwd(), 'bin')
   */
  binDir?: string

  /**
   * Re-download even if the binary already exists.
   * @default false
   */
  force?: boolean
}

/**
 * Returns the path to the installed binary, or `null` if not found.
 *
 * Resolution order:
 * 1. `MOCKLY_BINARY_PATH` env var (absolute path to pre-staged binary)
 * 2. `<binDir>/mockly[.exe]` (downloaded by `install()`)
 * 3. `<cwd>/node_modules/.bin/mockly[.exe]` (future: native npm wrapper)
 */
export function getBinaryPath(binDir?: string): string | null {
  const ext = process.platform === 'win32' ? '.exe' : ''

  if (process.env.MOCKLY_BINARY_PATH) {
    const p = resolve(process.env.MOCKLY_BINARY_PATH)
    // Respect the user's explicit choice: if the path doesn't exist, return null
    // instead of silently falling through to the bundled binary.
    return existsSync(p) ? p : null
  }

  // Bundled binary from platform sub-package (installed via optionalDependencies).
  const bundled = getBundledBinaryPath(ext)
  if (bundled) return bundled

  const dir = binDir ?? join(process.cwd(), 'bin')
  const fromBinDir = join(dir, `mockly${ext}`)
  if (existsSync(fromBinDir)) return fromBinDir

  const fromModules = resolve(process.cwd(), 'node_modules', '.bin', `mockly${ext}`)
  if (existsSync(fromModules)) return fromModules

  return null
}

/**
 * Downloads (or locates) the Mockly binary and returns its path.
 *
 * Environment variables (all optional):
 * - `MOCKLY_BINARY_PATH`       — use this exact binary; skips all download logic
 * - `MOCKLY_NO_INSTALL`        — throw instead of downloading (for air-gapped envs
 *                                 where the binary is staged externally)
 * - `MOCKLY_DOWNLOAD_BASE_URL` — base URL override for Artifactory / internal mirrors
 * - `MOCKLY_VERSION`           — binary version override
 * - `HTTPS_PROXY` / `HTTP_PROXY` — route the download through an HTTP proxy
 *
 * @returns Absolute path to the installed binary.
 */
export async function install(opts: InstallOptions = {}): Promise<string> {
  const ext = process.platform === 'win32' ? '.exe' : ''
  const binDir = opts.binDir ?? join(process.cwd(), 'bin')
  const binPath = join(binDir, `mockly${ext}`)

  // 1. MOCKLY_BINARY_PATH — use a pre-staged binary without downloading
  if (process.env.MOCKLY_BINARY_PATH) {
    const staged = resolve(process.env.MOCKLY_BINARY_PATH)
    if (!existsSync(staged)) {
      throw new Error(
        `MOCKLY_BINARY_PATH is set to "${staged}" but the file does not exist.\n` +
        `Stage the binary for platform "${process.platform}/${process.arch}" before running tests.`
      )
    }
    return staged
  }

  // 2. Bundled binary via optionalDependencies — no download needed.
  const bundled = getBundledBinaryPath(ext)
  if (bundled && !opts.force) return bundled

  // 3. Already installed — skip unless force
  if (!opts.force && existsSync(binPath)) {
    return binPath
  }

  // 4. MOCKLY_NO_INSTALL — fail fast with actionable instructions
  if (process.env.MOCKLY_NO_INSTALL) {
    throw new Error(
      `MOCKLY_NO_INSTALL is set but no Mockly binary was found.\n\n` +
      `To resolve this, choose one of:\n` +
      `  a) Stage the binary manually:\n` +
      `       Place the binary at: ${binPath}\n` +
      `       Download from: https://github.com/dever-labs/mockly/releases\n\n` +
      `  b) Set MOCKLY_BINARY_PATH to the absolute path of an existing binary.\n\n` +
      `  c) Use MOCKLY_DOWNLOAD_BASE_URL to point to an internal mirror:\n` +
      `       MOCKLY_DOWNLOAD_BASE_URL=https://artifactory.company.com/artifactory/github-releases/dever-labs/mockly/releases/download`
    )
  }

  // 5. Download, and verify against the release's checksums file
  const version = opts.version ?? process.env.MOCKLY_VERSION ?? DEFAULT_MOCKLY_VERSION
  let baseUrl = opts.baseUrl ?? process.env.MOCKLY_DOWNLOAD_BASE_URL ?? GITHUB_BASE
  while (baseUrl.endsWith('/')) baseUrl = baseUrl.slice(0, -1)
  const asset = assetName(process.platform, process.arch)
  const url = `${baseUrl}/${version}/${asset}`
  const checksumsUrl = `${baseUrl}/${version}/${CHECKSUMS_ASSET}`

  mkdirSync(binDir, { recursive: true })

  const listing = (await downloadFile(checksumsUrl, readText)).toString('utf-8')
  const want = parseChecksum(listing, asset)
  if (!want) throw new Error(`${checksumsUrl} has no sha256 for ${asset}`)

  console.log(`mockly-node: downloading ${asset} from ${url}`)
  // A temporary file beside the binary, renamed into place once verified, so
  // a failed or corrupt download never leaves a binary at binPath.
  const tmp = join(binDir, `.mockly-download-${process.pid}-${Date.now()}`)
  try {
    const got = await downloadFile(url, (res) => saveTo(res, tmp))
    if (got !== want) {
      throw new Error(`checksum mismatch for ${url}: ${CHECKSUMS_ASSET} lists sha256 ${want}, the download has ${got}`)
    }
    if (process.platform !== 'win32') {
      chmodSync(tmp, 0o755)
    }
    renameSync(tmp, binPath)
  } finally {
    rmSync(tmp, { force: true })
  }

  console.log(`mockly-node: installed at ${binPath}`)
  return binPath
}

/**
 * The release asset listing every other asset's sha256 (goreleaser's
 * checksum.name_template in .goreleaser.yaml). A mirror set with
 * MOCKLY_DOWNLOAD_BASE_URL must serve it beside the binaries.
 */
const CHECKSUMS_ASSET = 'checksums.txt'

/**
 * Finds `asset`'s sha256 in a sha256sum-style listing ("<hex>  <name>" per
 * line; a "*" before the name marks binary mode), or returns null.
 * @internal
 */
export function parseChecksum(listing: string, asset: string): string | null {
  for (const line of listing.split('\n')) {
    const fields = line.trim().split(/\s+/)
    if (fields.length === 2 && fields[1].replace(/^\*/, '') === asset && /^[0-9a-fA-F]{64}$/.test(fields[0])) {
      return fields[0].toLowerCase()
    }
  }
  return null
}

/** Maps `${process.platform}-${process.arch}` to the platform sub-package name. */
const PLATFORM_PACKAGES: Record<string, string> = {
  'linux-x64':    '@dever-labs/mockly-driver-linux-x64',
  'linux-arm64':  '@dever-labs/mockly-driver-linux-arm64',
  'darwin-x64':   '@dever-labs/mockly-driver-darwin-x64',
  'darwin-arm64': '@dever-labs/mockly-driver-darwin-arm64',
  'win32-x64':    '@dever-labs/mockly-driver-win32-x64',
}

/**
 * Tries to find the mockly binary bundled in the matching platform sub-package.
 * Returns the path if found, null otherwise.
 */
function getBundledBinaryPath(ext: string): string | null {
  const platformKey = `${process.platform}-${process.arch}`
  const pkgName = PLATFORM_PACKAGES[platformKey]
  if (!pkgName) return null

  try {
    const req = createRequire(import.meta.url)
    const pkgJsonPath = req.resolve(`${pkgName}/package.json`)
    const candidate = join(dirname(pkgJsonPath), 'bin', `mockly${ext}`)
    if (existsSync(candidate)) return candidate
  } catch {
    // optional dep not installed — fall through to download
  }
  return null
}



/**
 * The release asset holding the binary for a Node platform/arch: goreleaser's
 * archive name_template "mockly-{{ .Os }}-{{ .Arch }}" (.goreleaser.yaml),
 * with ".exe" on Windows. Windows has an amd64 build only.
 * @internal
 */
export function assetName(platform: string, arch: string): string {
  const os = ({ linux: 'linux', darwin: 'darwin', win32: 'windows' } as Record<string, string>)[platform]
  const goArch = ({ x64: 'amd64', arm64: 'arm64' } as Record<string, string>)[arch]
  if (!os || !goArch || (os === 'windows' && goArch !== 'amd64')) {
    throw new Error(
      `Unsupported platform: ${platform}/${arch}.\n` +
      `Supported: linux and darwin on x64 (amd64) or arm64, win32 on x64.\n` +
      `For other platforms, build from source: https://github.com/dever-labs/mockly`
    )
  }
  return `mockly-${os}-${goArch}${os === 'windows' ? '.exe' : ''}`
}

// ─── Download ─────────────────────────────────────────────────────────────────

function getProxyUrl(): string | undefined {
  return (
    process.env.HTTPS_PROXY ??
    process.env.https_proxy ??
    process.env.npm_config_https_proxy ??
    process.env.HTTP_PROXY ??
    process.env.http_proxy ??
    process.env.npm_config_proxy
  )
}

/** Consumes a 200 response's body. */
type Consume<T> = (res: IncomingMessage) => Promise<T>

function downloadFile<T>(url: string, consume: Consume<T>): Promise<T> {
  const proxyUrl = getProxyUrl()
  // The proxy tunnels HTTPS (CONNECT); a plain-HTTP mirror is fetched directly.
  return proxyUrl && url.startsWith('https://')
    ? downloadViaProxy(url, consume, proxyUrl)
    : downloadDirect(url, consume)
}

/** Streams the body to dest and resolves with its sha256 in hex. */
function saveTo(res: IncomingMessage, dest: string): Promise<string> {
  return new Promise((resolve, reject) => {
    const hash = createHash('sha256')
    const ws = createWriteStream(dest)
    const fail = (err: Error) => {
      ws.destroy()
      reject(err)
    }
    res.on('data', (chunk: Buffer) => hash.update(chunk))
    res.on('error', (err) => fail(new Error(`the download was cut off before the end (${err.message})`)))
    ws.on('error', fail)
    // 'close', not 'finish': the file is closed before it is renamed (Windows).
    ws.on('close', () => {
      if (!ws.writableFinished) return // destroyed: already rejected
      if (res.complete) resolve(hash.digest('hex'))
      else reject(new Error('the download was cut off before the end'))
    })
    res.pipe(ws)
  })
}

/** Reads a small body (the checksums file) into memory. */
function readText(res: IncomingMessage): Promise<Buffer> {
  return new Promise((resolve, reject) => {
    const chunks: Buffer[] = []
    let size = 0
    res.on('data', (chunk: Buffer) => {
      size += chunk.length
      if (size > 1 << 20) res.destroy(new Error('the checksums file is larger than 1 MiB'))
      else chunks.push(chunk)
    })
    res.on('error', reject)
    res.on('end', () => {
      if (res.complete) resolve(Buffer.concat(chunks))
      else reject(new Error('the download was cut off before the end'))
    })
  })
}

const REDIRECTS = new Set([301, 302, 303, 307, 308])

function downloadDirect<T>(url: string, consume: Consume<T>): Promise<T> {
  return new Promise((resolve, reject) => {
    const get = (u: string) => {
      const client = u.startsWith('https://') ? https : http
      client.get(u, { headers: { 'User-Agent': 'mockly-install' } }, (res) => {
        if (REDIRECTS.has(res.statusCode ?? 0)) {
          res.resume()
          if (!res.headers.location) {
            reject(new Error(`HTTP ${res.statusCode} from ${u} — redirect with no Location header`))
            return
          }
          const next = new URL(res.headers.location, u).toString()
          if (u.startsWith('https://') && !next.startsWith('https://')) {
            reject(new Error(`Refusing redirect to non-HTTPS URL: ${res.headers.location}`))
            return
          }
          get(next)
          return
        }
        if (res.statusCode !== 200) {
          res.resume()
          reject(new Error(`HTTP ${res.statusCode} from ${u}`))
          return
        }
        consume(res).then(resolve, (err: Error) => reject(new Error(`downloading ${u}: ${err.message}`)))
      }).on('error', (err) => reject(new Error(`downloading ${u}: ${err.message}`)))
    }
    get(url)
  })
}

/**
 * Downloads via HTTP CONNECT proxy (for environments where HTTPS_PROXY /
 * HTTP_PROXY is set but MOCKLY_DOWNLOAD_BASE_URL cannot be used).
 *
 * For Artifactory, prefer setting MOCKLY_DOWNLOAD_BASE_URL instead — it is
 * simpler and avoids CONNECT tunnel complexity.
 */
function downloadViaProxy<T>(targetUrl: string, consume: Consume<T>, proxyUrl: string): Promise<T> {
  return new Promise((resolve, reject) => {
    const target = new URL(targetUrl)
    const proxy = new URL(proxyUrl)

    const connectOpts: http.RequestOptions = {
      host: proxy.hostname,
      port: parseInt(proxy.port, 10) || 3128,
      method: 'CONNECT',
      path: `${target.hostname}:443`,
      headers: {},
    }

    if (proxy.username) {
      const password = proxy.password || ''
      const auth = Buffer.from(`${decodeURIComponent(proxy.username)}:${decodeURIComponent(password)}`).toString('base64')
      ;(connectOpts.headers as Record<string, string>)['Proxy-Authorization'] = `Basic ${auth}`
    }

    const connectReq = http.request(connectOpts)

    connectReq.on('connect', (_res, socket) => {
      // Wrap the plain socket in TLS to complete the HTTPS tunnel
      const tlsSocket = tls.connect({ socket, servername: target.hostname })

      const req = https.request(
        {
          createConnection: () => tlsSocket,
          hostname: target.hostname,
          path: target.pathname + target.search,
          method: 'GET',
          headers: { 'User-Agent': 'mockly-install' },
        },
        (res) => {
          if (REDIRECTS.has(res.statusCode ?? 0)) {
            tlsSocket.destroy()
            if (!res.headers.location) {
              reject(new Error(`HTTP ${res.statusCode} from ${targetUrl} — redirect with no Location header`))
              return
            }
            const next = new URL(res.headers.location, targetUrl).toString()
            if (!next.startsWith('https://')) {
              reject(new Error(`Refusing redirect to non-HTTPS URL: ${res.headers.location}`))
              return
            }
            downloadViaProxy(next, consume, proxyUrl).then(resolve, reject)
            return
          }
          if (res.statusCode !== 200) {
            tlsSocket.destroy()
            reject(new Error(`HTTP ${res.statusCode} from ${targetUrl} (via proxy ${proxyUrl})`))
            return
          }
          consume(res).then(
            (value) => {
              tlsSocket.destroy()
              resolve(value)
            },
            (err: Error) => {
              tlsSocket.destroy()
              reject(new Error(`downloading ${targetUrl}: ${err.message}`))
            },
          )
        }
      )
      req.on('error', (err) => {
        tlsSocket.destroy()
        reject(err)
      })
      req.end()
    })

    connectReq.on('error', reject)
    connectReq.end()
  })
}
