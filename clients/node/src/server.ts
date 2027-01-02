import { spawn, ChildProcess } from 'child_process'
import { copyFileSync, existsSync, mkdtempSync, readFileSync, renameSync, rmSync, statSync, writeFileSync } from 'fs'
import { dirname, join } from 'path'
import { tmpdir } from 'os'
import yaml from 'js-yaml'
import type {
  ActiveScenariosResponse,
  CallEntry,
  CallSummary,
  FaultConfig,
  HttpMock,
  MockResponsePatch,
  MocklyServerOptions,
  PackOptions,
  Scenario,
} from './types.js'
import type { InstallOptions } from './install.js'
import { install, getBinaryPath } from './install.js'
import { getFreePorts, sleep } from './utils.js'
import { registryTokenEnv } from './registryToken.js'
import { toPackSpec, validatePackEntry } from './packEntry.js'
import type { PackEntry } from './packEntry.js'

/**
 * Controls a Mockly server process for use in integration tests.
 *
 * @example
 * ```ts
 * // Recommended: ensure binary is installed, then start
 * const server = await MocklyServer.ensure()
 *
 * await server.addMock({
 *   id: 'get-users',
 *   request: { method: 'GET', path: '/users' },
 *   response: { status: 200, body: '[{"id":1}]', headers: { 'Content-Type': 'application/json' } },
 * })
 *
 * // Point your HTTP client at server.httpBase
 * const res = await fetch(`${server.httpBase}/users`)
 *
 * await server.stop()
 * ```
 */
export class MocklyServer {
  private proc: ChildProcess | null = null

  private constructor(
    readonly httpPort: number,
    readonly apiPort: number,
  ) {}

  /** Base URL of the HTTP mock server — e.g. `http://127.0.0.1:45123` */
  get httpBase(): string { return `http://127.0.0.1:${this.httpPort}` }

  /** Base URL of the management API — e.g. `http://127.0.0.1:45124` */
  get apiBase(): string { return `http://127.0.0.1:${this.apiPort}` }

  /**
   * Installs the Mockly binary if it is not already present, then starts the
   * server. This is the recommended entry point for most test setups.
   *
   * Respects all `InstallOptions` and their corresponding environment
   * variables — see {@link install} for details.
   */
  static async ensure(opts: MocklyServerOptions & InstallOptions = {}): Promise<MocklyServer> {
    checkOptions(opts)
    if (!getBinaryPath(opts.binDir)) {
      await install(opts)
    }
    return MocklyServer.create(opts)
  }

  /**
   * Starts the server using an already-installed binary.
   * Throws immediately if the binary cannot be found — call `ensure()` instead
   * if you want automatic installation.
   *
   * Ports are allocated atomically (both held open simultaneously) to avoid
   * TOCTOU races where another process could claim a port between allocations.
   * If startup fails due to a port conflict, create() retries up to 3 times
   * with freshly allocated ports before giving up.
   */
  static async create(opts: MocklyServerOptions = {}): Promise<MocklyServer> {
    checkOptions(opts)
    const MAX_ATTEMPTS = 3
    let lastError: Error | undefined

    for (let attempt = 0; attempt < MAX_ATTEMPTS; attempt++) {
      const [httpPort, apiPort] = await getFreePorts(2)
      const server = new MocklyServer(httpPort, apiPort)
      try {
        await server._start(opts)
        return server
      } catch (err) {
        await server.stop()
        if (!isPortConflict((err as Error).message)) throw err
        lastError = err as Error
      }
    }

    throw new Error(`Failed to start Mockly after ${MAX_ATTEMPTS} attempts: ${lastError?.message}`)
  }

  /** Kills the Mockly process and waits for it to exit. */
  async stop(): Promise<void> {
    const proc = this.proc
    if (proc) {
      if (proc.exitCode === null && proc.signalCode === null) {
        const exited = new Promise<void>((r) => proc.once('exit', () => r()))
        proc.kill()
        await exited
      }
      this.proc = null
    }
  }

  // ── Management API ──────────────────────────────────────────────────────────

  /**
   * Registers a new HTTP mock via the management API.
   * Mocks are matched in insertion order — the first match wins.
   *
   * **Header matching** uses exact string comparison.
   * Place more-specific mocks (with header requirements) before less-specific
   * fallbacks to ensure correct priority.
   */
  async addMock(mock: HttpMock): Promise<void> {
    const res = await this._post('/api/mocks/http', mock)
    if (!res.ok) throw new Error(`addMock(${mock.id}) failed: HTTP ${res.status}`)
  }

  /** Returns all configured HTTP mocks. */
  async listMocks(): Promise<HttpMock[]> {
    // mockly answers null, not [], when it has no HTTP mocks.
    return (await this._get<HttpMock[] | null>('/api/mocks/http')) ?? []
  }

  /** Replaces an existing mock definition and returns the updated mock. */
  async updateMock(id: string, mock: HttpMock): Promise<HttpMock> {
    return this._putAndRead<HttpMock>(`/api/mocks/http/${encodeURIComponent(id)}`, mock)
  }

  /** Applies a partial response patch to an existing mock and returns the updated mock. */
  async patchMock(id: string, patch: MockResponsePatch): Promise<HttpMock> {
    return this._patchAndRead<HttpMock>(`/api/mocks/http/${encodeURIComponent(id)}`, patch)
  }

  /** Removes a mock by id. */
  async deleteMock(id: string): Promise<void> {
    await fetch(`${this.apiBase}/api/mocks/http/${encodeURIComponent(id)}`, { method: 'DELETE' })
  }

  /**
   * Returns the full server state map: the local config's, or with
   * `options.pack` that pack's own state namespace.
   */
  async getState(options: PackOptions = {}): Promise<Record<string, string>> {
    return this._get<Record<string, string>>(withQuery('/api/state', { pack: options.pack }))
  }

  /**
   * Replaces or merges server state and returns the updated state map: the
   * local config's state, or with `options.pack` that pack's namespace.
   */
  async setState(kvMap: Record<string, string>, options: PackOptions = {}): Promise<Record<string, string>> {
    const res = await this._post(withQuery('/api/state', { pack: options.pack }), kvMap)
    if (!res.ok) throw new Error(`setState failed: HTTP ${res.status}`)
    return res.json() as Promise<Record<string, string>>
  }

  /**
   * Deletes a single state key: from the local config's state, or with
   * `options.pack` from that pack's own state namespace.
   */
  async deleteState(key: string, options: PackOptions = {}): Promise<void> {
    const res = await fetch(`${this.apiBase}${withQuery(`/api/state/${encodeURIComponent(key)}`, { pack: options.pack })}`, { method: 'DELETE' })
    if (!res.ok) throw new Error(`deleteState(${key}) failed: HTTP ${res.status}`)
  }

  /**
   * Returns recorded logs, optionally filtered by matched mock ID (with
   * `options.pack`, that pack's mock with that ID).
   */
  async getLogs(matchedId?: string, options: PackOptions = {}): Promise<CallEntry[]> {
    return this._get<CallEntry[]>(withQuery('/api/logs', { matched_id: matchedId, pack: options.pack }))
  }

  /** Clears all recorded logs. */
  async clearLogs(): Promise<void> {
    const res = await fetch(`${this.apiBase}/api/logs`, { method: 'DELETE' })
    if (!res.ok) throw new Error(`clearLogs failed: HTTP ${res.status}`)
  }

  /**
   * Returns the number of recorded logs, optionally filtered by matched mock
   * ID (with `options.pack`, that pack's mock with that ID).
   */
  async getLogsCount(matchedId?: string, options: PackOptions = {}): Promise<number> {
    const res = await this._get<{ count: number }>(withQuery('/api/logs/count', { matched_id: matchedId, pack: options.pack }))
    return res.count
  }

  /** Returns all configured scenarios. */
  async listScenarios(): Promise<Scenario[]> {
    return this._get<Scenario[]>('/api/scenarios')
  }

  /** Creates a scenario and returns the created value. */
  async createScenario(scenario: Scenario): Promise<Scenario> {
    const res = await this._post('/api/scenarios', scenario)
    if (!res.ok) throw new Error(`createScenario(${scenario.id}) failed: HTTP ${res.status}`)
    return res.json() as Promise<Scenario>
  }

  /**
   * Returns a scenario by ID: the local one, or with `options.pack` that
   * pack's (read-only) scenario.
   */
  async getScenario(id: string, options: PackOptions = {}): Promise<Scenario> {
    return this._get<Scenario>(withQuery(`/api/scenarios/${encodeURIComponent(id)}`, { pack: options.pack }))
  }

  /** Replaces an existing scenario and returns the updated scenario. */
  async updateScenario(id: string, scenario: Scenario): Promise<Scenario> {
    return this._putAndRead<Scenario>(`/api/scenarios/${encodeURIComponent(id)}`, scenario)
  }

  /** Deletes a scenario by ID. */
  async deleteScenario(id: string): Promise<void> {
    const res = await fetch(`${this.apiBase}/api/scenarios/${encodeURIComponent(id)}`, { method: 'DELETE' })
    if (!res.ok) throw new Error(`deleteScenario(${id}) failed: HTTP ${res.status}`)
  }

  /** Returns all active scenario IDs together with their full definitions. */
  async listActiveScenarios(): Promise<ActiveScenariosResponse> {
    return this._get<ActiveScenariosResponse>('/api/scenarios/active')
  }

  /**
   * Activates a named scenario, patching the responses of referenced mocks.
   * The scenario must have been declared in `MocklyServerOptions.scenarios`,
   * or with `options.pack` come from that loaded mock pack.
   */
  async activateScenario(id: string, options: PackOptions = {}): Promise<void> {
    const res = await this._post(withQuery(`/api/scenarios/${encodeURIComponent(id)}/activate`, { pack: options.pack }), null)
    if (!res.ok) throw new Error(`activateScenario(${id}) failed: HTTP ${res.status}`)
  }

  /**
   * Deactivates a previously activated scenario: the local one, or with
   * `options.pack` that pack's.
   */
  async deactivateScenario(id: string, options: PackOptions = {}): Promise<void> {
    const res = await this._post(withQuery(`/api/scenarios/${encodeURIComponent(id)}/deactivate`, { pack: options.pack }), null)
    if (!res.ok) throw new Error(`deactivateScenario(${id}) failed: HTTP ${res.status}`)
  }

  /**
   * Enables global fault injection.
   * Faults apply to every request regardless of mock matching.
   */
  async setFault(config: FaultConfig): Promise<void> {
    const res = await this._post('/api/fault/http', config)
    if (!res.ok) throw new Error(`setFault failed: HTTP ${res.status}`)
  }

  /** Disables all active fault injection. */
  async clearFault(): Promise<void> {
    await fetch(`${this.apiBase}/api/fault`, { method: 'DELETE' })
  }

  /**
   * Returns the recorded calls for a specific HTTP mock.
   * @param mockId the mock ID to look up
   * @param options `pack` addresses that mock pack's mock instead of the local one
   */
  async getCalls(mockId: string, options: PackOptions = {}): Promise<CallSummary> {
    const res = await fetch(`${this.apiBase}${withQuery(`/api/calls/http/${encodeURIComponent(mockId)}`, { pack: options.pack })}`)
    if (!res.ok) throw new Error(`getCalls(${mockId}) failed: HTTP ${res.status}`)
    return res.json() as Promise<CallSummary>
  }

  /**
   * Clears recorded calls for a specific HTTP mock.
   * @param mockId the mock ID to clear calls for
   * @param options `pack` addresses that mock pack's mock instead of the local one
   */
  async clearCalls(mockId: string, options: PackOptions = {}): Promise<void> {
    const res = await fetch(`${this.apiBase}${withQuery(`/api/calls/http/${encodeURIComponent(mockId)}`, { pack: options.pack })}`, { method: 'DELETE' })
    if (!res.ok) throw new Error(`clearCalls(${mockId}) failed: HTTP ${res.status}`)
  }

  /** Clears all recorded HTTP calls across every mock. */
  async clearAllCalls(): Promise<void> {
    const res = await fetch(`${this.apiBase}/api/calls/http`, { method: 'DELETE' })
    if (!res.ok) throw new Error(`clearAllCalls() failed: HTTP ${res.status}`)
  }

  /**
   * Blocks until a mock has been called at least `count` times, or until
   * `timeout` expires. Throws if the timeout is reached first.
   *
   * @param mockId  the mock ID to wait on
   * @param count   minimum number of calls to wait for (default: 1)
   * @param timeout Go-style duration string, e.g. `'5s'`, `'500ms'` (default: `'10s'`)
   * @param options `pack` addresses that mock pack's mock instead of the local one
   */
  async waitForCalls(mockId: string, count = 1, timeout = '10s', options: PackOptions = {}): Promise<CallSummary> {
    const res = await this._post(withQuery(`/api/calls/http/${encodeURIComponent(mockId)}/wait`, { pack: options.pack }), { count, timeout })
    if (!res.ok) throw new Error(`waitForCalls(${mockId}, ${count}) timed out: HTTP ${res.status}`)
    return res.json() as Promise<CallSummary>
  }

  /**
   * Resets the server back to its startup state in a single call:
   *
   * - Removes dynamically added mocks (mocks from the startup config are preserved)
   * - Deactivates all scenarios
   * - Clears fault injection
   * - Clears recorded calls/logs and call counts, i.e. {@link getCalls} and
   *   {@link getLogs} return empty results right after `reset()` — there is no
   *   need to also call {@link clearAllCalls} or {@link clearLogs}
   * - Clears the entire state store ({@link getState} returns `{}` afterwards)
   *
   * Call this in `beforeEach`/`afterEach` to keep tests isolated.
   */
  async reset(): Promise<void> {
    await this._post('/api/reset', null)
  }

  // ── Private ─────────────────────────────────────────────────────────────────

  private async _start(opts: MocklyServerOptions): Promise<void> {
    const bin = getBinaryPath()
    if (!bin) {
      throw new Error(
        'Mockly binary not found. Use `MocklyServer.ensure()` instead of ' +
        '`MocklyServer.create()` to install automatically, or call `install()` first.\n' +
        'For pre-staged binaries set MOCKLY_BINARY_PATH to the absolute path.'
      )
    }

    // A directory of its own: `mockly start` reads and writes mockly.lock
    // next to the config. It is only read at startup, so it goes once
    // Mockly is ready (or failed to start).
    const dir = mkdtempSync(join(tmpdir(), 'mockly-node-'))
    try {
      const cfgPath = this._writeConfig(opts.scenarios ?? [], opts.packs ?? [], dir)
      const lockPath = join(dir, 'mockly.lock')
      if (opts.lockFile && existsSync(opts.lockFile)) copyFileSync(opts.lockFile, lockPath)

      const args = ['start', '--config', cfgPath, `--api-port=${this.apiPort}`]
      if (opts.frozenLockfile) args.push('--frozen-lockfile')
      if (opts.offline) args.push('--offline')
      if (opts.denyYanked) args.push('--deny-yanked')
      const tokens = registryTokenEnv(opts.registryTokens)

      let stderrOutput = ''
      const proc = spawn(bin, args, {
        stdio: ['ignore', 'pipe', 'pipe'],
        ...(Object.keys(tokens).length > 0 ? { env: { ...process.env, ...tokens } } : {}),
      })
      this.proc = proc
      let exited = false
      proc.once('exit', () => { exited = true })
      proc.stderr?.on('data', (chunk: Buffer) => { stderrOutput += chunk.toString() })
      proc.on('error', (err) => { stderrOutput += `mockly spawn error: ${err.message}\n`; exited = true })

      try {
        await this._waitReady(opts.startupTimeoutMs ?? DEFAULT_STARTUP_TIMEOUT_MS, () => exited)
      } catch (err) {
        const detail = stderrOutput.trim() ? `
Mockly output:
${stderrOutput.trim()}` : ''
        throw new Error(`${(err as Error).message}${detail}`)
      }

      if (opts.updateLock && opts.lockFile) copyBackLock(lockPath, opts.lockFile)
    } finally {
      rmSync(dir, { recursive: true, force: true })
    }
  }

  private _writeConfig(scenarios: Scenario[], packs: Array<string | PackEntry> = [], dir: string = mkdtempSync(join(tmpdir(), 'mockly-node-'))): string {
    const cfgPath = join(dir, 'mockly.yaml')

    const config: Record<string, unknown> = {
      mockly: { api: { port: this.apiPort } },
      protocols: { http: { enabled: true, port: this.httpPort } },
    }

    if (scenarios.length > 0) {
      config.scenarios = scenarios.map((s) => ({
        id: s.id,
        name: s.name,
        ...(s.description !== undefined ? { description: s.description } : {}),
        patches: s.patches.map((p) => {
          const patch: Record<string, unknown> = { mock_id: p.mock_id }
          if (p.status !== undefined) patch.status = p.status
          if (p.body !== undefined) patch.body = p.body
          if (p.headers !== undefined) patch.headers = p.headers
          if (p.delay !== undefined) patch.delay = p.delay
          if (p.disabled !== undefined) patch.disabled = p.disabled
          return patch
        }),
      }))
    }

    if (packs.length > 0) config.packs = packs.map(toPackSpec)

    writeFileSync(cfgPath, yaml.dump(config), 'utf-8')
    return cfgPath
  }

  private async _waitReady(maxMs = DEFAULT_STARTUP_TIMEOUT_MS, hasExited: () => boolean = () => false): Promise<void> {
    const deadline = Date.now() + maxMs
    while (Date.now() < deadline) {
      if (hasExited()) throw new Error('Mockly exited before it became ready')
      try {
        const res = await fetch(`${this.apiBase}/api/protocols`, {
          signal: AbortSignal.timeout(300),
        })
        if (res.ok) return
      } catch { /* not ready yet */ }
      await sleep(50)
    }
    throw new Error(`Mockly did not become ready on port ${this.apiPort} within ${maxMs}ms`)
  }

  private async _get<T>(path: string): Promise<T> {
    const res = await fetch(`${this.apiBase}${path}`)
    if (!res.ok) throw new Error(`GET ${path} failed: HTTP ${res.status}`)
    return res.json() as Promise<T>
  }

  private _post(path: string, body: unknown): Promise<Response> {
    return fetch(`${this.apiBase}${path}`, {
      method: 'POST',
      headers: body !== null ? { 'Content-Type': 'application/json' } : {},
      body: body !== null ? JSON.stringify(body) : undefined,
    })
  }

  private _put(path: string, body: unknown): Promise<Response> {
    return fetch(`${this.apiBase}${path}`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    })
  }

  private _patch(path: string, body: unknown): Promise<Response> {
    return fetch(`${this.apiBase}${path}`, {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    })
  }

  private async _putAndRead<T>(path: string, body: unknown): Promise<T> {
    const res = await this._put(path, body)
    if (!res.ok) throw new Error(`PUT ${path} failed: HTTP ${res.status}`)
    return res.json() as Promise<T>
  }

  private async _patchAndRead<T>(path: string, body: unknown): Promise<T> {
    const res = await this._patch(path, body)
    if (!res.ok) throw new Error(`PATCH ${path} failed: HTTP ${res.status}`)
    return res.json() as Promise<T>
  }
}

/**
 * Writes the lock Mockly used back to the project's lock file when it
 * differs, through a temporary file and a rename.
 */
function copyBackLock(src: string, dst: string): void {
  if (!existsSync(src)) return // no packs: mockly never wrote one
  const data = readFileSync(src)
  if (existsSync(dst) && statSync(dst).isFile() && readFileSync(dst).equals(data)) return
  const tmp = join(dirname(dst), `.mockly.lock-${process.pid}-${Date.now()}`)
  try {
    writeFileSync(tmp, data)
    renameSync(tmp, dst)
  } catch (err) {
    rmSync(tmp, { force: true })
    throw err
  }
}

/** How long each start attempt waits for the management API by default. */
const DEFAULT_STARTUP_TIMEOUT_MS = 10_000

/** Rejects options mockly would refuse, before anything is installed or started. */
function checkOptions(opts: MocklyServerOptions): void {
  if (opts.offline && opts.denyYanked) {
    throw new Error(
      "denyYanked can't be combined with offline: --deny-yanked reads each pack's yank state from the registry",
    )
  }
  if (opts.startupTimeoutMs !== undefined && !(opts.startupTimeoutMs > 0)) {
    throw new Error(`startupTimeoutMs must be positive, got ${opts.startupTimeoutMs}`)
  }
  if (opts.updateLock && !opts.lockFile) {
    throw new Error('updateLock needs a lockFile to write the lock back to')
  }
  if (opts.lockFile && !opts.updateLock && !existsSync(opts.lockFile)) {
    throw new Error(`lockFile ${opts.lockFile} does not exist`)
  }
  for (const entry of opts.packs ?? []) validatePackEntry(entry)
  registryTokenEnv(opts.registryTokens) // fail fast on an invalid host
}

/**
 * Whether a failed start lost a port: mockly prints Go's "bind: address
 * already in use" on Unix and WSAEADDRINUSE's text ("Only one usage of each
 * socket address ... is normally permitted") on Windows.
 * @internal
 */
export function isPortConflict(errorMessage: string): boolean {
  return /address already in use|EADDRINUSE|only one usage of each socket address/i.test(errorMessage)
}

/** Appends the set (non-empty) query parameters to path, URL-encoded. */
function withQuery(path: string, params: Record<string, string | undefined>): string {
  const query = Object.entries(params)
    .filter((kv): kv is [string, string] => typeof kv[1] === 'string' && kv[1] !== '')
    .map(([k, v]) => `${k}=${encodeURIComponent(v)}`)
    .join('&')
  return query ? `${path}?${query}` : path
}
