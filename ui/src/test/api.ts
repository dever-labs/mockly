import { vi } from 'vitest'

/**
 * The part of a Response the client reads. A hand-made object rather than a
 * Response, whose constructor refuses some statuses (204) in jsdom.
 */
export function fakeResponse(status: number, text = '', statusText = ''): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    statusText,
    text: async () => text,
    json: async () => JSON.parse(text),
  } as Response
}

/** A request the page sent, as the fake API received it. */
export interface Call {
  method: string
  /** Path and query, without the /api prefix, still encoded. */
  url: string
  body: unknown
}

type Reply = { status?: number; body?: unknown }
type Handler = Reply | ((call: Call) => Reply)

/**
 * Replaces fetch with a fake management API. `routes` maps "METHOD /path"
 * (the path as sent, query included) to a reply; anything else answers 404.
 * The returned list collects every request in order.
 */
export function fakeApi(routes: Record<string, Handler>): Call[] {
  const calls: Call[] = []
  vi.stubGlobal('fetch', vi.fn(async (input: string, init?: RequestInit) => {
    const call: Call = {
      method: init?.method ?? 'GET',
      url: input.replace(/^\/api/, ''),
      body: typeof init?.body === 'string' ? JSON.parse(init.body) : undefined,
    }
    calls.push(call)
    const handler = routes[`${call.method} ${call.url}`]
    const reply = typeof handler === 'function' ? handler(call) : handler ?? { status: 404, body: { error: 'no route' } }
    const status = reply.status ?? 200
    return fakeResponse(status, reply.body === undefined ? '' : JSON.stringify(reply.body))
  }))
  return calls
}

/** The requests other than reads: what an action on the page changed. */
export const writes = (calls: Call[]) => calls.filter((c) => c.method !== 'GET')
