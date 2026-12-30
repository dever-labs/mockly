import type { HTTPMock, WebSocketMock, GRPCMock, ProtocolInfo, LogEntry, Scenario, ActiveScenarios } from '../types'

const BASE = '/api'

async function req<T>(path: string, options?: RequestInit): Promise<T> {
  const res = await fetch(BASE + path, {
    ...options,
    headers: { 'Content-Type': 'application/json', ...options?.headers },
  })
  if (!res.ok) {
    const err = await res.json().catch(() => ({ error: res.statusText }))
    throw new Error(err.error ?? res.statusText)
  }
  if (res.status === 204) return undefined as T
  const text = await res.text()
  return (text ? JSON.parse(text) : undefined) as T
}

/**
 * What a mock or scenario is sent as: without the fields only the server
 * sets. `source` is rejected by the API when set, and `effective_path` when
 * it no longer describes the entry (as after editing its path).
 */
function writable<T extends object>(entry: T): Omit<T, 'source' | 'effective_path'> {
  const copy: { source?: unknown; effective_path?: unknown } & T = { ...entry }
  delete copy.source
  delete copy.effective_path
  return copy
}

/** One path segment: an id may contain "/", "?" or "%". */
const seg = encodeURIComponent

/** "?pack=<source>" for an entry of a pack, "" for a local one. */
const packQuery = (source?: string) => (source ? `?pack=${encodeURIComponent(source)}` : '')

export const getProtocols = () => req<ProtocolInfo[]>('/protocols')

export const getHTTPMocks = () => req<HTTPMock[]>('/mocks/http')
export const createHTTPMock = (m: Omit<HTTPMock, 'id'> & { id?: string }) =>
  req<HTTPMock>('/mocks/http', { method: 'POST', body: JSON.stringify(writable(m)) })
export const updateHTTPMock = (id: string, m: HTTPMock) =>
  req<HTTPMock>(`/mocks/http/${seg(id)}`, { method: 'PUT', body: JSON.stringify(writable(m)) })
export const deleteHTTPMock = (id: string) =>
  req<{ deleted: string }>(`/mocks/http/${seg(id)}`, { method: 'DELETE' })

export const getWSMocks = () => req<WebSocketMock[]>('/mocks/websocket')
export const createWSMock = (m: Omit<WebSocketMock, 'id'> & { id?: string }) =>
  req<WebSocketMock>('/mocks/websocket', { method: 'POST', body: JSON.stringify(writable(m)) })
export const updateWSMock = (id: string, m: WebSocketMock) =>
  req<WebSocketMock>(`/mocks/websocket/${seg(id)}`, { method: 'PUT', body: JSON.stringify(writable(m)) })
export const deleteWSMock = (id: string) =>
  req<{ deleted: string }>(`/mocks/websocket/${seg(id)}`, { method: 'DELETE' })

export const getGRPCMocks = () => req<GRPCMock[]>('/mocks/grpc')
export const createGRPCMock = (m: Omit<GRPCMock, 'id'> & { id?: string }) =>
  req<GRPCMock>('/mocks/grpc', { method: 'POST', body: JSON.stringify(writable(m)) })
export const updateGRPCMock = (id: string, m: GRPCMock) =>
  req<GRPCMock>(`/mocks/grpc/${seg(id)}`, { method: 'PUT', body: JSON.stringify(writable(m)) })
export const deleteGRPCMock = (id: string) =>
  req<{ deleted: string }>(`/mocks/grpc/${seg(id)}`, { method: 'DELETE' })

// State. The local config's mocks share one state; each pack has a
// namespace of its own, addressed with ?pack=.
export const getStateNamespaces = () => req<{ namespaces: string[] }>('/state/namespaces')
export const getState = (pack?: string) => req<Record<string, string>>(`/state${packQuery(pack)}`)
export const setState = (data: Record<string, string>, pack?: string) =>
  req<Record<string, string>>(`/state${packQuery(pack)}`, { method: 'POST', body: JSON.stringify(data) })
export const deleteStateKey = (key: string, pack?: string) =>
  req<{ deleted: string }>(`/state/${seg(key)}${packQuery(pack)}`, { method: 'DELETE' })

export const getLogs = () => req<LogEntry[]>('/logs')
export const clearLogs = () => req<{ status: string }>('/logs', { method: 'DELETE' })
export const resetAll = () => req<{ status: string }>('/reset', { method: 'POST' })

// Scenarios
export const getScenarios = () => req<Scenario[]>('/scenarios')
export const getActiveScenarios = () => req<ActiveScenarios>('/scenarios/active')
export const createScenario = (sc: Omit<Scenario, 'id'> & { id?: string }) =>
  req<Scenario>('/scenarios', { method: 'POST', body: JSON.stringify(writable(sc)) })
export const updateScenario = (id: string, sc: Scenario) =>
  req<Scenario>(`/scenarios/${seg(id)}`, { method: 'PUT', body: JSON.stringify(writable(sc)) })
export const deleteScenario = (id: string) =>
  req<{ deleted: string }>(`/scenarios/${seg(id)}`, { method: 'DELETE' })
// A pack's scenario (sc.source set) is addressed with ?pack=; without it the
// API means the local scenario with that id.
export const activateScenario = (sc: Pick<Scenario, 'id' | 'source'>) =>
  req<{ activated: string; active: string[] }>(`/scenarios/${seg(sc.id)}/activate${packQuery(sc.source)}`, { method: 'POST' })
export const deactivateScenario = (sc: Pick<Scenario, 'id' | 'source'>) =>
  req<{ deactivated: string; active: string[] }>(`/scenarios/${seg(sc.id)}/deactivate${packQuery(sc.source)}`, { method: 'POST' })

// Fault injection
export const getAllFaults = () => req<Record<string, unknown>>('/fault')
export const clearAllFaults = () => req<void>('/fault', { method: 'DELETE' })
export const getProtocolFault = (protocol: string) => req<unknown>(`/fault/${seg(protocol)}`)
export const getEffectiveProtocolFault = (protocol: string) => req<unknown>(`/fault/${seg(protocol)}/effective`)
export const setProtocolFault = (protocol: string, fault: unknown) =>
  req<unknown>(`/fault/${seg(protocol)}`, { method: 'POST', body: JSON.stringify(fault) })
export const clearProtocolFault = (protocol: string) =>
  req<void>(`/fault/${seg(protocol)}`, { method: 'DELETE' })
