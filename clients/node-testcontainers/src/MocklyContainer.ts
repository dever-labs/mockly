import { existsSync } from 'fs'
import { resolve } from 'path'
import { inspect } from 'util'
import { GenericContainer, Wait } from 'testcontainers'
import { registryTokenEnv } from './registryToken.js'
import { toPackSpec, validatePackEntry } from './packEntry.js'
import type { PackEntry } from './packEntry.js'
import type { StartedTestContainer } from 'testcontainers'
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

export const DEFAULT_IMAGE = 'ghcr.io/dever-labs/mockly:latest'
export const HTTP_PORT = 8090
export const API_PORT = 9091
export const CONTAINER_CONFIG_PATH = '/config/mockly.yaml'
export const CONTAINER_LOCK_PATH = '/config/mockly.lock'
export const CONTAINER_CACHE_DIR = '/cache'

const DEFAULT_CONFIG = `mockly:
  api:
    port: 9091
protocols:
  http:
    enabled: true
    port: 8090
`

export class MocklyContainerBuilder {
  private image = DEFAULT_IMAGE
  private inlineConfig: string | undefined
  private options: MocklyServerOptions = {}

  withImage(image: string): this {
    this.image = image
    return this
  }

  withInlineConfig(yaml: string): this {
    this.inlineConfig = yaml
    return this
  }

  withOptions(options: MocklyServerOptions): this {
    this.options = options
    return this
  }

  /** What console.log()/util.inspect() show: the registry tokens are redacted. */
  [inspect.custom](depth: number, options: object, inspectFn: typeof inspect = inspect): string {
    const tokens = this.options.registryTokens
    const redacted = tokens
      ? Object.fromEntries(Object.keys(tokens).map((host) => [host, '[REDACTED]']))
      : undefined
    const shown = {
      image: this.image,
      inlineConfig: this.inlineConfig,
      options: { ...this.options, ...(redacted ? { registryTokens: redacted } : {}) },
    }
    return `MocklyContainerBuilder ${inspectFn(shown, { ...options, depth })}`
  }

  async start(): Promise<StartedMocklyContainer> {
    const opts = this.options
    if (opts.offline && opts.denyYanked) {
      throw new Error(
        "denyYanked can't be combined with offline: --deny-yanked reads each pack's yank state from the registry",
      )
    }
    if (opts.lockFile && !existsSync(opts.lockFile)) {
      throw new Error(`lockFile ${opts.lockFile} does not exist`)
    }
    for (const entry of opts.packs ?? []) validatePackEntry(entry)
    const tokens = registryTokenEnv(opts.registryTokens)
    const configYaml = withPacks(this.inlineConfig ?? buildConfigYaml(opts), opts.packs ?? [])
    const cmd = ['start', '-c', CONTAINER_CONFIG_PATH]
    if (opts.frozenLockfile) cmd.push('--frozen-lockfile')
    if (opts.offline) cmd.push('--offline')
    if (opts.denyYanked) cmd.push('--deny-yanked')

    let container = new GenericContainer(this.image)
      .withExposedPorts(HTTP_PORT, API_PORT, ...(opts.exposedPorts ?? []))
      .withCommand(cmd)
      .withCopyContentToContainer([
        {
          content: Buffer.from(configYaml),
          target: CONTAINER_CONFIG_PATH,
          mode: 0o644,
        },
      ])
    if (opts.lockFile) {
      container = container.withCopyFilesToContainer([{ source: opts.lockFile, target: CONTAINER_LOCK_PATH, mode: 0o644 }])
    }
    const env: Record<string, string> = { ...tokens }
    if (opts.cacheDir) {
      env.MOCKLY_CACHE_DIR = CONTAINER_CACHE_DIR
      // Absolute, or Docker would take a relative path for a named volume.
      container = container.withBindMounts([{ source: resolve(opts.cacheDir), target: CONTAINER_CACHE_DIR, mode: 'rw' }])
    }
    if (Object.keys(env).length > 0) container = container.withEnvironment(env)

    const started = await container
      .withWaitStrategy(
        Wait.forHttp('/api/protocols', API_PORT).withStartupTimeout(60_000)
      )
      .start()

    return new StartedMocklyContainer(started)
  }
}

/**
 * Appends a top-level packs: block for refs to a config. Throws when the config
 * has a top-level packs: key already: YAML forbids the duplicate key, and
 * mockly would see only one of the two lists.
 */
function withPacks(configYaml: string, packs: Array<string | PackEntry>): string {
  if (packs.length === 0) return configYaml
  if (/^packs[ \t]*:/m.test(configYaml)) {
    throw new Error(
      'the inline config already has a top-level packs: block; list every pack there or in options.packs, not both',
    )
  }
  const sep = configYaml === '' || configYaml.endsWith('\n') ? '' : '\n'
  return configYaml + sep + 'packs:\n' + packs.map(packYaml).join('')
}

function packYaml(entry: string | PackEntry): string {
  const spec = toPackSpec(entry)
  let out = `  - ref: ${yamlString(spec.ref as string)}\n`
  if (spec.path_prefix !== undefined) out += `    path_prefix: ${yamlString(spec.path_prefix as string)}\n`
  if (spec.port_offset !== undefined) out += `    port_offset: ${spec.port_offset as number}\n`
  if (spec.allow !== undefined) out += `    allow: [${(spec.allow as string[]).map(yamlString).join(', ')}]\n`
  return out
}

export class StartedMocklyContainer {
  constructor(private readonly container: StartedTestContainer) {}

  getHttpBase(): string {
    return `http://${this.container.getHost()}:${this.container.getMappedPort(HTTP_PORT)}`
  }

  getApiBase(): string {
    return `http://${this.container.getHost()}:${this.container.getMappedPort(API_PORT)}`
  }

  /** The host port a container port (one of `exposedPorts`) is mapped to. */
  getMappedPort(port: number): number {
    return this.container.getMappedPort(port)
  }

  /** The host the container's mapped ports are reachable on. */
  getHost(): string {
    return this.container.getHost()
  }

  async stop(): Promise<void> {
    await this.container.stop()
  }

  async addMock(mock: HttpMock): Promise<void> {
    const res = await this.post('/api/mocks/http', mock)
    this.assertOk(res, `addMock(${mock.id})`)
  }

  async listMocks(): Promise<HttpMock[]> {
    return this.getJson<HttpMock[]>('/api/mocks/http')
  }

  async updateMock(id: string, mock: HttpMock): Promise<HttpMock> {
    return this.putAndRead<HttpMock>(`/api/mocks/http/${encodeURIComponent(id)}`, mock)
  }

  async patchMock(id: string, patch: MockResponsePatch): Promise<HttpMock> {
    return this.patchAndRead<HttpMock>(`/api/mocks/http/${encodeURIComponent(id)}`, patch)
  }

  async deleteMock(id: string): Promise<void> {
    const res = await this.delete(`/api/mocks/http/${encodeURIComponent(id)}`)
    this.assertOk(res, `deleteMock(${id})`)
  }

  /** The local config's state, or with `options.pack` that pack's own namespace. */
  async getState(options: PackOptions = {}): Promise<Record<string, string>> {
    return this.getJson<Record<string, string>>(withPack('/api/state', options.pack))
  }

  /** Writes keys to the local state, or with `options.pack` that pack's namespace. */
  async setState(kvMap: Record<string, string>, options: PackOptions = {}): Promise<Record<string, string>> {
    return this.postAndRead<Record<string, string>>(withPack('/api/state', options.pack), kvMap)
  }

  /** Deletes a key from the local state, or with `options.pack` that pack's namespace. */
  async deleteState(key: string, options: PackOptions = {}): Promise<void> {
    const res = await this.delete(withPack(`/api/state/${encodeURIComponent(key)}`, options.pack))
    this.assertOk(res, `deleteState(${key})`)
  }

  async reset(): Promise<void> {
    const res = await this.post('/api/reset', null)
    this.assertOk(res, 'reset')
  }

  async listScenarios(): Promise<Scenario[]> {
    return this.getJson<Scenario[]>('/api/scenarios')
  }

  async createScenario(scenario: Scenario): Promise<Scenario> {
    return this.postAndRead<Scenario>('/api/scenarios', scenario)
  }

  /** The local scenario with that ID, or with `options.pack` that pack's. */
  async getScenario(id: string, options: PackOptions = {}): Promise<Scenario> {
    return this.getJson<Scenario>(withPack(`/api/scenarios/${encodeURIComponent(id)}`, options.pack))
  }

  async updateScenario(id: string, scenario: Scenario): Promise<Scenario> {
    return this.putAndRead<Scenario>(`/api/scenarios/${encodeURIComponent(id)}`, scenario)
  }

  async deleteScenario(id: string): Promise<void> {
    const res = await this.delete(`/api/scenarios/${encodeURIComponent(id)}`)
    this.assertOk(res, `deleteScenario(${id})`)
  }

  async listActiveScenarios(): Promise<ActiveScenariosResponse> {
    return this.getJson<ActiveScenariosResponse>('/api/scenarios/active')
  }

  /** Activates the local scenario with that ID, or with `options.pack` that pack's. */
  async activateScenario(id: string, options: PackOptions = {}): Promise<void> {
    const res = await this.post(withPack(`/api/scenarios/${encodeURIComponent(id)}/activate`, options.pack), null)
    this.assertOk(res, `activateScenario(${id})`)
  }

  /** Deactivates the local scenario with that ID, or with `options.pack` that pack's. */
  async deactivateScenario(id: string, options: PackOptions = {}): Promise<void> {
    const res = await this.post(withPack(`/api/scenarios/${encodeURIComponent(id)}/deactivate`, options.pack), null)
    this.assertOk(res, `deactivateScenario(${id})`)
  }

  async setFault(config: FaultConfig): Promise<void> {
    const res = await this.post('/api/fault/http', config)
    this.assertOk(res, 'setFault')
  }

  async clearFault(): Promise<void> {
    const res = await this.delete('/api/fault')
    this.assertOk(res, 'clearFault')
  }

  /** With `options.pack`, matchedId names that mock pack's mock. */
  async getLogs(matchedId?: string, options: PackOptions = {}): Promise<CallEntry[]> {
    return this.getJson<CallEntry[]>(this.withMatchedId('/api/logs', matchedId, options.pack))
  }

  async clearLogs(): Promise<void> {
    const res = await this.delete('/api/logs')
    this.assertOk(res, 'clearLogs')
  }

  /** With `options.pack`, matchedId names that mock pack's mock. */
  async getLogsCount(matchedId?: string, options: PackOptions = {}): Promise<number> {
    const data = await this.getJson<{ count: number }>(
      this.withMatchedId('/api/logs/count', matchedId, options.pack)
    )
    return data.count
  }

  /** With `options.pack`, the calls of that mock pack's mock with that ID. */
  async getCalls(mockId: string, options: PackOptions = {}): Promise<CallSummary> {
    return this.getJson<CallSummary>(withPack(`/api/calls/http/${encodeURIComponent(mockId)}`, options.pack))
  }

  /** With `options.pack`, clears that mock pack's mock with that ID. */
  async clearCalls(mockId: string, options: PackOptions = {}): Promise<void> {
    const res = await this.delete(withPack(`/api/calls/http/${encodeURIComponent(mockId)}`, options.pack))
    this.assertOk(res, `clearCalls(${mockId})`)
  }

  async clearAllCalls(): Promise<void> {
    const res = await this.delete('/api/calls/http')
    this.assertOk(res, 'clearAllCalls()')
  }

  /** With `options.pack`, waits on that mock pack's mock with that ID. */
  async waitForCalls(mockId: string, count = 1, timeout = '10s', options: PackOptions = {}): Promise<CallSummary> {
    return this.postAndRead<CallSummary>(
      withPack(`/api/calls/http/${encodeURIComponent(mockId)}/wait`, options.pack),
      { count, timeout }
    )
  }

  private assertOk(res: Response, operation: string): void {
    if (!res.ok) {
      throw new Error(`${operation} failed: HTTP ${res.status}`)
    }
  }

  private withMatchedId(path: string, matchedId?: string, pack?: string): string {
    if (matchedId === undefined) {
      return withPack(path, pack)
    }

    const params = new URLSearchParams({ matched_id: matchedId })
    if (pack) {
      params.set('pack', pack)
    }
    return `${path}?${params.toString()}`
  }

  private async getJson<T>(path: string): Promise<T> {
    const res = await this.get(path)
    this.assertOk(res, `GET ${path}`)
    return res.json() as Promise<T>
  }

  private async postAndRead<T>(path: string, body: unknown): Promise<T> {
    const res = await this.post(path, body)
    this.assertOk(res, `POST ${path}`)
    return res.json() as Promise<T>
  }

  private async putAndRead<T>(path: string, body: unknown): Promise<T> {
    const res = await this.put(path, body)
    this.assertOk(res, `PUT ${path}`)
    return res.json() as Promise<T>
  }

  private async patchAndRead<T>(path: string, body: unknown): Promise<T> {
    const res = await this.patch(path, body)
    this.assertOk(res, `PATCH ${path}`)
    return res.json() as Promise<T>
  }

  private async get(path: string): Promise<Response> {
    return fetch(`${this.getApiBase()}${path}`)
  }

  private async post(path: string, body: unknown): Promise<Response> {
    return fetch(`${this.getApiBase()}${path}`, {
      method: 'POST',
      headers: body !== null ? { 'Content-Type': 'application/json' } : {},
      body: body !== null ? JSON.stringify(body) : undefined,
    })
  }

  private async put(path: string, body: unknown): Promise<Response> {
    return fetch(`${this.getApiBase()}${path}`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    })
  }

  private async patch(path: string, body: unknown): Promise<Response> {
    return fetch(`${this.getApiBase()}${path}`, {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    })
  }

  private async delete(path: string): Promise<Response> {
    return fetch(`${this.getApiBase()}${path}`, { method: 'DELETE' })
  }
}

/** Appends `?pack=<pack>` to path when a (non-empty) pack is given. */
function withPack(path: string, pack?: string): string {
  return pack ? `${path}?${new URLSearchParams({ pack }).toString()}` : path
}

function buildConfigYaml(options: MocklyServerOptions): string {
  const scenarios = options.scenarios ?? []

  if (scenarios.length === 0) {
    return DEFAULT_CONFIG
  }

  const lines = [
    'mockly:',
    '  api:',
    `    port: ${API_PORT}`,
    'protocols:',
    '  http:',
    '    enabled: true',
    `    port: ${HTTP_PORT}`,
    'scenarios:',
  ]

  for (const scenario of scenarios) {
    lines.push(`  - id: ${yamlString(scenario.id)}`)
    lines.push(`    name: ${yamlString(scenario.name)}`)
    if (scenario.description !== undefined) {
      lines.push(`    description: ${yamlString(scenario.description)}`)
    }
    lines.push('    patches:')

    for (const patch of scenario.patches) {
      lines.push(`      - mock_id: ${yamlString(patch.mock_id)}`)
      if (patch.status !== undefined) {
        lines.push(`        status: ${patch.status}`)
      }
      if (patch.body !== undefined) {
        lines.push(`        body: ${yamlString(patch.body)}`)
      }
      if (patch.headers !== undefined) {
        if (Object.keys(patch.headers).length === 0) {
          lines.push('        headers: {}')
        } else {
          lines.push('        headers:')
          for (const [key, value] of Object.entries(patch.headers)) {
            lines.push(`          ${yamlString(key)}: ${yamlString(value)}`)
          }
        }
      }
      if (patch.delay !== undefined) {
        lines.push(`        delay: ${yamlString(patch.delay)}`)
      }
      if (patch.disabled !== undefined) {
        lines.push(`        disabled: ${patch.disabled}`)
      }
    }
  }

  return `${lines.join('\n')}\n`
}

function yamlString(value: string): string {
  return JSON.stringify(value)
}
