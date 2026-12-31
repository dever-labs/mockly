import type { PackEntry } from './packEntry.js'

/** Request matching criteria for an HTTP mock. */
export interface MockRequest {
  method: string
  path: string
  /** Exact header value matching — e.g. `{ Authorization: '******' }` */
  headers?: Record<string, string>
}

/** Response definition for an HTTP mock. */
export interface MockResponse {
  status: number
  body?: string
  headers?: Record<string, string>
  /** Artificial delay — e.g. `'100ms'`, `'1s'` */
  delay?: string
}

/** Partial response update for an existing HTTP mock. */
export interface MockResponsePatch {
  status?: number
  body?: string
  headers?: Record<string, string>
  /** Artificial delay — e.g. `'100ms'`, `'1s'` */
  delay?: string
}

/** A full HTTP mock definition. */
export interface HttpMock {
  id: string
  request: MockRequest
  response: MockResponse
}

/** A single patch applied when a scenario is activated. */
export interface ScenarioPatch {
  mock_id: string
  status?: number
  body?: string
  headers?: Record<string, string>
  delay?: string
  disabled?: boolean
}

/** A named scenario that patches one or more mock responses when activated. */
export interface Scenario {
  id: string
  name: string
  description?: string
  patches: ScenarioPatch[]
}

/** Active scenario state reported by the server. */
export interface ActiveScenariosResponse {
  active: string[]
  scenarios: Scenario[]
}

/** Global fault injection configuration. */
export interface FaultConfig {
  enabled: boolean
  /** Artificial delay added to every request — e.g. `'200ms'` */
  delay?: string
  /** Override the HTTP status of every matched response */
  status?: number
  /** Probability (0–1) that the override fires; 0 means always */
  error_rate?: number
}

/** A single recorded HTTP request captured by the Mockly server. */
export interface CallEntry {
  id: string
  timestamp: string
  protocol: string
  method?: string
  path: string
  status?: number
  duration_ms: number
  headers?: Record<string, string>
  body?: string
  matched_id?: string
  /**
   * The mock pack (`host/namespace/name`) the matched mock came from;
   * absent for a local mock or an unmatched request.
   */
  matched_source?: string
  path_params?: Record<string, string>
}

/**
 * Options for a helper that addresses a mock, scenario or state by ID.
 */
export interface PackOptions {
  /**
   * Address the mock (or scenario) with that ID in a loaded mock pack
   * instead of the local config's — or, for the state helpers, that pack's
   * own state namespace: the pack's `host/namespace/name`, without a
   * version. Sent as the management API's `?pack=`; left out, the local one.
   */
  pack?: string
}

/** Summary of recorded calls for a specific HTTP mock. */
export interface CallSummary {
  mock_id: string
  count: number
  calls: CallEntry[]
}

/** Options accepted by `MocklyContainerBuilder.withOptions()`. */
export interface MocklyServerOptions {
  /** Scenarios to include in the startup config. */
  scenarios?: Scenario[]
  /**
   * Mock packs to merge in at startup: references as in a `packs:` entry's
   * `ref` (`[host/]namespace/name[:tag]`), appended to the config (the
   * generated one or the inline one) as a top-level `packs:` block — or
   * {@link PackEntry} objects with a `portOffset`, `pathPrefix` or `allow`
   * list. A pack's mocks are served on the ports the pack declares, plus its
   * `portOffset` (see `exposedPorts`). An
   * inline config with a `packs:` block of its own can't be combined with
   * this: list every pack in one place.
   */
  packs?: Array<string | PackEntry>
  /**
   * Host path of the project's `mockly.lock`, copied to `/config/mockly.lock`,
   * next to the config, so the versions it pins are used. `start()` fails when
   * the file does not exist.
   */
  lockFile?: string
  /** Pass `--frozen-lockfile`: fail unless the lock pins exactly the declared packs. */
  frozenLockfile?: boolean
  /** Pass `--offline`: packs come from the lock and the pack cache only. */
  offline?: boolean
  /** Pass `--deny-yanked`: fail instead of warning when a pack version in use was yanked. */
  denyYanked?: boolean
  /**
   * Registry host (`host[:port]`) → bearer token, set as
   * `MOCKLY_REGISTRY_TOKEN_<HOST>` in the container's environment.
   */
  registryTokens?: Record<string, string>
  /**
   * Host directory bind-mounted as the pack cache (`MOCKLY_CACHE_DIR=/cache`),
   * so packs are not downloaded on every run. The container runs as UID
   * 65532, which must be able to write to it for downloads and
   * `--frozen-lockfile`.
   */
  cacheDir?: string
  /**
   * More container ports to expose, e.g. those a pack's own servers listen
   * on: the port the pack declares plus its entry's `portOffset` (a pack on
   * 8080 with `portOffset: 100` needs 8180).
   */
  exposedPorts?: number[]
}
