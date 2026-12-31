import type { PackEntry } from './packEntry.js'

/** Authentication requirement for an HTTP mock. */
export interface AuthRequirement {
  /** Authentication scheme. */
  type: 'bearer' | 'basic' | 'api_key' | 'ntlm' | 'digest'
  /** Expected bearer token (`bearer` only). Supports `*` and `re:…` regex. */
  token?: string
  /** Expected Basic auth username (`basic` only). */
  username?: string
  /** Expected Basic auth password (`basic` only). */
  password?: string
  /** Header name carrying the API key (`api_key` only). Mutually exclusive with `query`. */
  header?: string
  /** Query param name carrying the API key (`api_key` only). Mutually exclusive with `header`. */
  query?: string
  /** Expected API key value (`api_key` only). Supports `*` and `re:…` regex. */
  value?: string
}

/** Request matching criteria for an HTTP mock. */
export interface MockRequest {
  method: string
  path: string
  /** Exact header value matching — e.g. `{ Authorization: 'Bearer token123' }` */
  headers?: Record<string, string>
  /** Required query params — values support `*` as a wildcard. */
  query?: Record<string, string>
  /** Requires the incoming request to carry valid credentials. */
  auth?: AuthRequirement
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

/** Options accepted by `MocklyServer.create()`. */
export interface MocklyServerOptions {
  /** Scenarios to include in the startup config. */
  scenarios?: Scenario[]
  /**
   * Mock packs to merge in at startup: references as in a `packs:` entry's
   * `ref` (`[host/]namespace/name[:tag]`), or {@link PackEntry} objects with
   * a `portOffset`, `pathPrefix` or `allow` list. A pack's mocks are served
   * on the ports the pack declares, plus its `portOffset`.
   */
  packs?: Array<string | PackEntry>
  /**
   * Path of the project's `mockly.lock`. It is copied next to the generated
   * config before start, so the versions it pins are used. Starting fails when
   * it does not exist, unless `updateLock` is set (the write-back creates it).
   */
  lockFile?: string
  /**
   * Write the lock Mockly ended up with back to `lockFile` (only when it
   * changed), which it needs. Default `false`: tests never rewrite a committed lock on their own.
   */
  updateLock?: boolean
  /** Pass `--frozen-lockfile`: fail unless the lock pins exactly the declared packs. */
  frozenLockfile?: boolean
  /** Pass `--offline`: packs come from the lock and the local cache only. */
  offline?: boolean
  /**
   * Pass `--deny-yanked`: fail instead of warning when a pack version in use
   * was yanked. It needs the network, so it can't be combined with `offline`.
   */
  denyYanked?: boolean
  /**
   * Registry host (`host[:port]`) → bearer token, set as
   * `MOCKLY_REGISTRY_TOKEN_<HOST>` on the mockly process only.
   */
  registryTokens?: Record<string, string>
  /** How long each start attempt waits for the management API, in milliseconds (default 10000); must be positive. */
  startupTimeoutMs?: number
}
