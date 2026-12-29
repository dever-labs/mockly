import { describe, expect, it, vi } from 'vitest'
import * as api from './client'
import type { HTTPMock, Scenario } from '../types'
import { fakeResponse } from '../test/api'

/** Stubs fetch with one reply and returns the spy. */
function stubFetch(status = 200, body: unknown = {}, statusText = '') {
  const spy = vi.fn(async (input: string, init?: RequestInit) => {
    void input
    void init
    return fakeResponse(status, body === undefined ? '' : typeof body === 'string' ? body : JSON.stringify(body), statusText)
  })
  vi.stubGlobal('fetch', spy)
  return spy
}

/** [method, url, parsed body] of the only request sent. */
function sent(spy: ReturnType<typeof stubFetch>) {
  expect(spy).toHaveBeenCalledTimes(1)
  const [url, init] = spy.mock.calls[0]
  return [init?.method ?? 'GET', url, init?.body ? JSON.parse(init.body as string) : undefined] as const
}

const httpMock: HTTPMock = {
  id: 'm1',
  request: { method: 'GET', path: '/x' },
  response: { status: 200 },
}

describe('requests', () => {
  const pack = 'reg.example.com/acme/pay'
  const sc: Scenario = { id: 's1', name: 'S' }
  const packSc: Scenario = { id: 's1', name: 'S', source: pack }
  const cases: Array<[string, () => Promise<unknown>, string, string, unknown?]> = [
    ['getProtocols', () => api.getProtocols(), 'GET', '/api/protocols'],
    ['getHTTPMocks', () => api.getHTTPMocks(), 'GET', '/api/mocks/http'],
    ['createHTTPMock', () => api.createHTTPMock(httpMock), 'POST', '/api/mocks/http', httpMock],
    ['updateHTTPMock', () => api.updateHTTPMock('m1', httpMock), 'PUT', '/api/mocks/http/m1', httpMock],
    ['deleteHTTPMock', () => api.deleteHTTPMock('m1'), 'DELETE', '/api/mocks/http/m1'],
    ['getWSMocks', () => api.getWSMocks(), 'GET', '/api/mocks/websocket'],
    ['createWSMock', () => api.createWSMock({ path: '/ws' }), 'POST', '/api/mocks/websocket', { path: '/ws' }],
    ['updateWSMock', () => api.updateWSMock('w1', { id: 'w1', path: '/ws' }), 'PUT', '/api/mocks/websocket/w1', { id: 'w1', path: '/ws' }],
    ['deleteWSMock', () => api.deleteWSMock('w1'), 'DELETE', '/api/mocks/websocket/w1'],
    ['getGRPCMocks', () => api.getGRPCMocks(), 'GET', '/api/mocks/grpc'],
    ['createGRPCMock', () => api.createGRPCMock({ method: 'Get' }), 'POST', '/api/mocks/grpc', { method: 'Get' }],
    ['updateGRPCMock', () => api.updateGRPCMock('g1', { id: 'g1', method: 'Get' }), 'PUT', '/api/mocks/grpc/g1', { id: 'g1', method: 'Get' }],
    ['deleteGRPCMock', () => api.deleteGRPCMock('g1'), 'DELETE', '/api/mocks/grpc/g1'],
    ['getStateNamespaces', () => api.getStateNamespaces(), 'GET', '/api/state/namespaces'],
    ['getState (local)', () => api.getState(), 'GET', '/api/state'],
    ['getState (local, empty pack)', () => api.getState(''), 'GET', '/api/state'],
    ['getState (pack)', () => api.getState(pack), 'GET', `/api/state?pack=${encodeURIComponent(pack)}`],
    ['setState (local)', () => api.setState({ a: '1' }), 'POST', '/api/state', { a: '1' }],
    ['setState (pack)', () => api.setState({ a: '1' }, pack), 'POST', '/api/state?pack=reg.example.com%2Facme%2Fpay', { a: '1' }],
    ['deleteStateKey (local)', () => api.deleteStateKey('k'), 'DELETE', '/api/state/k'],
    ['deleteStateKey (pack)', () => api.deleteStateKey('k', pack), 'DELETE', '/api/state/k?pack=reg.example.com%2Facme%2Fpay'],
    ['getLogs', () => api.getLogs(), 'GET', '/api/logs'],
    ['clearLogs', () => api.clearLogs(), 'DELETE', '/api/logs'],
    ['resetAll', () => api.resetAll(), 'POST', '/api/reset'],
    ['getScenarios', () => api.getScenarios(), 'GET', '/api/scenarios'],
    ['getActiveScenarios', () => api.getActiveScenarios(), 'GET', '/api/scenarios/active'],
    ['createScenario', () => api.createScenario(sc), 'POST', '/api/scenarios', sc],
    ['updateScenario', () => api.updateScenario('s1', sc), 'PUT', '/api/scenarios/s1', sc],
    ['deleteScenario', () => api.deleteScenario('s1'), 'DELETE', '/api/scenarios/s1'],
    ['activateScenario (local)', () => api.activateScenario(sc), 'POST', '/api/scenarios/s1/activate'],
    ['activateScenario (pack)', () => api.activateScenario(packSc), 'POST', '/api/scenarios/s1/activate?pack=reg.example.com%2Facme%2Fpay'],
    ['deactivateScenario (local)', () => api.deactivateScenario(sc), 'POST', '/api/scenarios/s1/deactivate'],
    ['deactivateScenario (pack)', () => api.deactivateScenario(packSc), 'POST', '/api/scenarios/s1/deactivate?pack=reg.example.com%2Facme%2Fpay'],
    ['getAllFaults', () => api.getAllFaults(), 'GET', '/api/fault'],
    ['clearAllFaults', () => api.clearAllFaults(), 'DELETE', '/api/fault'],
    ['getProtocolFault', () => api.getProtocolFault('http'), 'GET', '/api/fault/http'],
    ['getEffectiveProtocolFault', () => api.getEffectiveProtocolFault('http'), 'GET', '/api/fault/http/effective'],
    ['setProtocolFault', () => api.setProtocolFault('grpc', { delay: '1s' }), 'POST', '/api/fault/grpc', { delay: '1s' }],
    ['clearProtocolFault', () => api.clearProtocolFault('grpc'), 'DELETE', '/api/fault/grpc'],
  ]

  it.each(cases)('%s', async (_name, call, method, url, body) => {
    const spy = stubFetch()
    await call()
    expect(sent(spy)).toEqual([method, url, body])
  })

  it('covers every exported request function', () => {
    const tested = new Set(cases.map(([name]) => name.split(' ')[0]))
    const exported = Object.entries(api).filter(([, v]) => typeof v === 'function').map(([k]) => k)
    expect(exported.filter((k) => !tested.has(k))).toEqual([])
  })

  it('sends JSON with a Content-Type header', async () => {
    const spy = stubFetch()
    await api.setState({ a: '1' })
    expect(spy.mock.calls[0][1]?.headers).toEqual({ 'Content-Type': 'application/json' })
  })
})

describe('writable', () => {
  it('drops the fields only the server sets', async () => {
    const spy = stubFetch()
    await api.updateHTTPMock('m1', { ...httpMock, source: 'reg/acme/pay', effective_path: '/pay/x' })
    const [, , body] = sent(spy)
    expect(body).toEqual(httpMock)
    expect(body).not.toHaveProperty('source')
    expect(body).not.toHaveProperty('effective_path')
  })

  it('does not change the caller’s object', async () => {
    stubFetch()
    const sc: Scenario = { id: 's1', name: 'S', source: 'reg/acme/pay' }
    await api.createScenario(sc)
    expect(sc.source).toBe('reg/acme/pay')
  })
})

describe('ids in paths', () => {
  // Ids are user-chosen: each must stay one path segment and keep its query
  // string to itself.
  it.each([
    ['a/b', 'a%2Fb'],
    ['a?b=1', 'a%3Fb%3D1'],
    ['100%', '100%25'],
    ['a b#c', 'a%20b%23c'],
  ])('encodes %s', async (id, encoded) => {
    const spy = stubFetch()
    await api.deleteHTTPMock(id)
    await api.updateWSMock(id, { id, path: '/ws' })
    await api.deleteGRPCMock(id)
    await api.updateScenario(id, { id, name: 'S' })
    await api.activateScenario({ id, source: 'reg/p' })
    await api.deleteStateKey(id, 'reg/p')
    expect(spy.mock.calls.map(([url]) => url)).toEqual([
      `/api/mocks/http/${encoded}`,
      `/api/mocks/websocket/${encoded}`,
      `/api/mocks/grpc/${encoded}`,
      `/api/scenarios/${encoded}`,
      `/api/scenarios/${encoded}/activate?pack=reg%2Fp`,
      `/api/state/${encoded}?pack=reg%2Fp`,
    ])
  })
})

describe('responses', () => {
  it('parses a JSON body', async () => {
    stubFetch(200, [{ protocol: 'http', enabled: true, port: 1, mocks: 2 }])
    await expect(api.getProtocols()).resolves.toEqual([{ protocol: 'http', enabled: true, port: 1, mocks: 2 }])
  })

  it('answers undefined for 204 and for an empty body', async () => {
    stubFetch(204, undefined)
    await expect(api.clearAllFaults()).resolves.toBeUndefined()
    stubFetch(200, '')
    await expect(api.clearProtocolFault('http')).resolves.toBeUndefined()
  })

  it('throws the API’s error message', async () => {
    stubFetch(409, { error: 'scenario "s1" comes from pack reg/p and is read-only' })
    await expect(api.updateScenario('s1', { id: 's1', name: 'S' })).rejects.toThrow(
      'scenario "s1" comes from pack reg/p and is read-only',
    )
  })

  it('falls back to the status text when the error body is not JSON', async () => {
    stubFetch(502, 'upstream down', 'Bad Gateway')
    await expect(api.getLogs()).rejects.toThrow('Bad Gateway')
  })

  it('falls back to the status text when the error body has no error field', async () => {
    stubFetch(500, { message: 'x' }, 'Internal Server Error')
    await expect(api.getLogs()).rejects.toThrow('Internal Server Error')
  })
})
