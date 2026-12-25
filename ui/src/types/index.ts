/**
 * Fields the management API sets and a client never does. An entry with a
 * `source` comes from a mock pack and is read-only: the API answers 409 to
 * any attempt to change or delete it.
 */
export interface PackSourced {
  /** The pack the entry comes from (host/namespace/name); absent for a local entry. */
  source?: string
}

export interface HTTPMock extends PackSourced {
  id: string
  /**
   * Where the mock answers, computed by the server from the path fields and
   * the pack's path prefix (e.g. "/pay/*"). Read-only: display it instead of
   * combining path_prefix and path.
   */
  effective_path?: string
  request: {
    method: string
    path: string
    path_regex?: string
    /** Set on mocks from a pack declared with path_prefix; read-only. */
    path_prefix?: string
    headers?: Record<string, string>
    query?: Record<string, string>
    body?: string
  }
  response: {
    status: number
    headers?: Record<string, string>
    body?: string
    delay?: string
  }
  state?: { key: string; value: string }
}

export interface WebSocketMock extends PackSourced {
  id: string
  path: string
  on_connect?: { send?: string; delay?: string }
  on_message?: Array<{ match: string; respond?: string; close?: boolean; delay?: string }>
  state?: { key: string; value: string }
}

export interface GRPCMock extends PackSourced {
  id: string
  method: string
  response?: Record<string, unknown>
  error?: { code: number; message: string }
  delay?: string
}

export interface ProtocolInfo {
  protocol: string
  enabled: boolean
  port: number
  mocks: number
}

export interface MockPatch {
  mock_id: string
  status?: number
  headers?: Record<string, string>
  body?: string
  delay?: string
  disabled?: boolean
}

export interface Scenario extends PackSourced {
  id: string
  name: string
  description?: string
  patches?: MockPatch[]
  faults?: Record<string, unknown>
}

export interface ActiveScenarios {
  /** A local scenario is named by its id, a pack's by "<source>/<id>". */
  active: string[]
  scenarios: Scenario[]
}

export const FAULT_PROTOCOLS = [
  'http', 'graphql', 'websocket', 'grpc', 'tcp', 'redis', 'mqtt', 'smtp',
  'snmp', 'dns', 'amqp', 'kafka', 'ldap', 'imap', 'ftp', 'memcached',
  'stomp', 'coap', 'sip',
] as const

export type FaultProtocol = (typeof FAULT_PROTOCOLS)[number]

export interface LogEntry {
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
}
