import { beforeEach, describe, expect, it, vi } from 'vitest'
import { act, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { LogsPage } from './LogsPage'
import { fakeApi, writes } from '../test/api'
import { renderPage } from '../test/render'
import type { LogEntry } from '../types'

/** Stands in for the browser's EventSource, which jsdom lacks. */
class FakeEventSource {
  static instances: FakeEventSource[] = []
  onmessage: ((e: MessageEvent) => void) | null = null
  closed = false
  url: string
  constructor(url: string) {
    this.url = url
    FakeEventSource.instances.push(this)
  }
  close() { this.closed = true }
  emit(entry: LogEntry) { this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(entry) })) }
}

const entry = (id: string, path: string, status = 200): LogEntry => ({
  id, path, status, protocol: 'http', method: 'GET', timestamp: '2026-01-01T10:00:00Z', duration_ms: 12, matched_id: 'm1',
})

beforeEach(() => {
  FakeEventSource.instances = []
  vi.stubGlobal('EventSource', FakeEventSource)
})

describe('LogsPage', () => {
  it('shows the logged requests and appends live ones', async () => {
    fakeApi({ 'GET /logs': { body: [entry('1', '/users')] } })
    renderPage(<LogsPage />)
    expect(await screen.findByText('/users')).toBeInTheDocument()
    expect(screen.getByText('12ms')).toBeInTheDocument()

    const es = FakeEventSource.instances.at(-1)!
    expect(es.url).toBe('/api/logs/stream')
    act(() => es.emit(entry('2', '/orders', 500)))
    expect(await screen.findByText('/orders')).toBeInTheDocument()
    expect(screen.getByText('500')).toBeInTheDocument()
  })

  it('stops streaming when paused', async () => {
    fakeApi({ 'GET /logs': { body: [] } })
    renderPage(<LogsPage />)
    expect(await screen.findByText('No requests logged yet.')).toBeInTheDocument()
    const es = FakeEventSource.instances.at(-1)!
    await userEvent.click(screen.getByRole('button', { name: '● Live' }))
    expect(es.closed).toBe(true)
    expect(screen.getByRole('button', { name: '○ Paused' })).toBeInTheDocument()
  })

  it('clears the logs', async () => {
    const calls = fakeApi({ 'GET /logs': { body: [entry('1', '/users')] }, 'DELETE /logs': { body: { status: 'cleared' } } })
    renderPage(<LogsPage />)
    await screen.findByText('/users')
    await userEvent.click(screen.getByRole('button', { name: 'Clear' }))
    await waitFor(() => expect(writes(calls)).toEqual([{ method: 'DELETE', url: '/logs', body: undefined }]))
  })

  it('shows why the logs could not be cleared', async () => {
    fakeApi({ 'GET /logs': { body: [] }, 'DELETE /logs': { status: 500, body: { error: 'log store locked' } } })
    renderPage(<LogsPage />)
    await userEvent.click(screen.getByRole('button', { name: 'Clear' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('log store locked')
  })
})
