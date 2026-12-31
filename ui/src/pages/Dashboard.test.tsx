import { describe, expect, it } from 'vitest'
import { screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { Dashboard } from './Dashboard'
import { fakeApi, writes } from '../test/api'
import { renderPage } from '../test/render'

const protocols = [
  { protocol: 'http', enabled: true, port: 8080, mocks: 3 },
  { protocol: 'grpc', enabled: false, port: 50051, mocks: 0 },
]

describe('Dashboard', () => {
  it('shows each protocol with its state, port and mock count, linking to its page', async () => {
    fakeApi({ 'GET /protocols': { body: protocols } })
    renderPage(<Dashboard />)
    const http = (await screen.findByText('HTTP')).closest('a')!
    expect(http).toHaveAttribute('href', '/http')
    expect(http).toHaveTextContent('running')
    expect(http).toHaveTextContent('3mocks · port 8080')
    const grpc = screen.getByText('GRPC').closest('a')!
    expect(grpc).toHaveAttribute('href', '/grpc')
    expect(grpc).toHaveTextContent('disabled')
  })

  it('resets everything', async () => {
    const calls = fakeApi({ 'GET /protocols': { body: protocols }, 'POST /reset': { body: { status: 'reset' } } })
    renderPage(<Dashboard />)
    await screen.findByText('HTTP')
    await userEvent.click(screen.getByRole('button', { name: 'Reset All' }))
    await waitFor(() => expect(writes(calls)).toEqual([{ method: 'POST', url: '/reset', body: undefined }]))
    // Reset invalidates every query, so the protocols are read again.
    await waitFor(() => expect(calls.filter((c) => c.url === '/protocols').length).toBeGreaterThan(1))
  })

  it('shows why the protocols could not be loaded', async () => {
    fakeApi({ 'GET /protocols': { status: 503, body: { error: 'starting up' } } })
    renderPage(<Dashboard />)
    expect(await screen.findByRole('alert')).toHaveTextContent('starting up')
  })
})
