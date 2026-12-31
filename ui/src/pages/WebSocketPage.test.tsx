import { describe, expect, it } from 'vitest'
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { WebSocketPage } from './WebSocketPage'
import { fakeApi, writes } from '../test/api'
import { renderPage } from '../test/render'
import type { WebSocketMock } from '../types'

const local: WebSocketMock = {
  id: 'chat',
  path: '/ws/chat',
  on_connect: { send: 'hello' },
  on_message: [{ match: 'ping', respond: 'pong' }],
}
const fromPack: WebSocketMock = { id: 'ticker', path: '/ws/ticker', source: 'reg/acme/market' }

const row = (id: string) => screen.getByText(id).parentElement as HTMLElement

describe('WebSocketPage', () => {
  it('lists the mocks with their rules', async () => {
    fakeApi({ 'GET /mocks/websocket': { body: [local, fromPack] } })
    renderPage(<WebSocketPage />)
    expect(await screen.findByText('/ws/chat')).toBeInTheDocument()
    expect(screen.getByText('"hello"')).toBeInTheDocument()
    expect(screen.getByText('"ping"')).toBeInTheDocument()
    expect(screen.getByText('"pong"')).toBeInTheDocument()
    expect(within(row('ticker')).getByText('pack reg/acme/market · read-only')).toBeInTheDocument()
    expect(within(row('ticker')).queryByRole('button')).not.toBeInTheDocument()
  })

  it('creates a mock with the rules typed as JSON', async () => {
    const calls = fakeApi({ 'GET /mocks/websocket': { body: [] }, 'POST /mocks/websocket': { status: 201, body: {} } })
    renderPage(<WebSocketPage />)
    const user = userEvent.setup()
    await user.click(await screen.findByRole('button', { name: '+ Add Mock' }))
    await user.clear(screen.getByLabelText('Path'))
    await user.type(screen.getByLabelText('Path'), '/ws/echo')
    const rules = screen.getByLabelText('on_message rules (JSON array)')
    await user.clear(rules)
    await user.click(rules)
    await user.paste('[{"match":"*","close":true}]')
    await user.tab()
    await user.click(screen.getByRole('button', { name: 'Save' }))

    await waitFor(() => expect(writes(calls)).toHaveLength(1))
    expect(writes(calls)[0]).toEqual({
      method: 'POST',
      url: '/mocks/websocket',
      body: { path: '/ws/echo', on_connect: { send: 'connected' }, on_message: [{ match: '*', close: true }] },
    })
  })

  it('deletes a mock', async () => {
    const calls = fakeApi({ 'GET /mocks/websocket': { body: [local] }, 'DELETE /mocks/websocket/chat': { body: { deleted: 'chat' } } })
    renderPage(<WebSocketPage />)
    await screen.findByText('chat')
    await userEvent.click(within(row('chat')).getByRole('button', { name: '✕' }))
    await waitFor(() => expect(writes(calls)).toEqual([{ method: 'DELETE', url: '/mocks/websocket/chat', body: undefined }]))
  })

  it('shows why a delete failed', async () => {
    fakeApi({ 'GET /mocks/websocket': { body: [local] }, 'DELETE /mocks/websocket/chat': { status: 404, body: { error: 'mock "chat" not found' } } })
    renderPage(<WebSocketPage />)
    await screen.findByText('chat')
    await userEvent.click(within(row('chat')).getByRole('button', { name: '✕' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('mock "chat" not found')
  })
})
