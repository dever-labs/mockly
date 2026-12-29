import { describe, expect, it } from 'vitest'
import { screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { FaultPage } from './FaultPage'
import { fakeApi, writes } from '../test/api'
import { renderPage } from '../test/render'

const draft = () => screen.getByPlaceholderText(/error_rate/)

function api(extra = {}) {
  return fakeApi({
    'GET /fault': { body: {} },
    'GET /fault/http': { body: null },
    'GET /fault/grpc': { body: { delay: '1s' } },
    ...extra,
  })
}

describe('FaultPage', () => {
  it('shows the selected protocol’s fault and all active faults', async () => {
    api({ 'GET /fault': { body: { grpc: { delay: '1s' } } } })
    renderPage(<FaultPage />)
    expect(await screen.findByText(/"grpc": \{/)).toBeInTheDocument()

    await userEvent.selectOptions(screen.getByRole('combobox'), 'grpc')
    expect(await screen.findByText('Clear grpc')).toBeInTheDocument()
    await waitFor(() => expect(screen.getByText('Current direct fault').nextElementSibling).toHaveTextContent('"delay": "1s"'))
  })

  it('says when no fault is active', async () => {
    api()
    renderPage(<FaultPage />)
    expect(await screen.findByText('No direct faults active.')).toBeInTheDocument()
  })

  it('sets and clears a fault for a protocol', async () => {
    const calls = api({ 'POST /fault/grpc': { body: {} }, 'DELETE /fault/grpc': {} })
    renderPage(<FaultPage />)
    const user = userEvent.setup()
    await user.selectOptions(screen.getByRole('combobox'), 'grpc')
    await user.clear(draft())
    await user.click(draft())
    await user.paste('{"delay":"200ms","error_rate":0.5}')
    await user.click(screen.getByRole('button', { name: 'Set fault' }))
    await user.click(screen.getByRole('button', { name: 'Clear grpc' }))

    await waitFor(() => expect(writes(calls)).toEqual([
      { method: 'POST', url: '/fault/grpc', body: { delay: '200ms', error_rate: 0.5 } },
      { method: 'DELETE', url: '/fault/grpc', body: undefined },
    ]))
  })

  it('refuses invalid JSON without sending it', async () => {
    const calls = api()
    renderPage(<FaultPage />)
    const user = userEvent.setup()
    await user.clear(draft())
    await user.type(draft(), 'nope')
    await user.click(screen.getByRole('button', { name: 'Set fault' }))
    expect(await screen.findByText('Invalid JSON')).toBeInTheDocument()
    expect(writes(calls)).toEqual([])
  })

  it('shows why the API refused a fault', async () => {
    api({ 'POST /fault/http': { status: 400, body: { error: 'error_rate must be between 0 and 1' } } })
    renderPage(<FaultPage />)
    await userEvent.click(screen.getByRole('button', { name: 'Set fault' }))
    expect(await screen.findByText('error_rate must be between 0 and 1')).toBeInTheDocument()
  })

  it('fetches the effective fault on demand', async () => {
    const calls = api({ 'GET /fault/http/effective': { body: { delay: '5s' } } })
    renderPage(<FaultPage />)
    await screen.findByText('No direct faults active.')
    expect(calls.some((c) => c.url === '/fault/http/effective')).toBe(false)
    await userEvent.click(screen.getByRole('button', { name: 'Get effective' }))
    await waitFor(() => expect(screen.getByText(/Effective fault/).nextElementSibling).toHaveTextContent('"delay": "5s"'))
  })

  it('clears all faults and shows a failure', async () => {
    const calls = api({ 'DELETE /fault': { status: 500, body: { error: 'boom' } } })
    renderPage(<FaultPage />)
    await userEvent.click(screen.getByRole('button', { name: 'Clear All' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('boom')
    expect(writes(calls)).toEqual([{ method: 'DELETE', url: '/fault', body: undefined }])
  })
})
