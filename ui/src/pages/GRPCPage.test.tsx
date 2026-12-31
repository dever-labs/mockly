import { describe, expect, it } from 'vitest'
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { GRPCPage } from './GRPCPage'
import { fakeApi, writes } from '../test/api'
import { renderPage } from '../test/render'
import type { GRPCMock } from '../types'

const local: GRPCMock = { id: 'get-user', method: 'GetUser', response: { id: '1' }, delay: '10ms' }
const failing: GRPCMock = { id: 'del-user', method: 'DeleteUser', error: { code: 7, message: 'denied' }, source: 'reg/acme/users' }

const row = (id: string) => screen.getByText(id).parentElement as HTMLElement

describe('GRPCPage', () => {
  it('lists the mocks, with errors and delays', async () => {
    fakeApi({ 'GET /mocks/grpc': { body: [local, failing] } })
    renderPage(<GRPCPage />)
    expect(await screen.findByText('GetUser')).toBeInTheDocument()
    expect(within(row('get-user')).getByText('10ms')).toBeInTheDocument()
    expect(within(row('del-user')).getByText('error 7')).toBeInTheDocument()
    expect(within(row('del-user')).getByText('pack reg/acme/users · read-only')).toBeInTheDocument()
    expect(within(row('del-user')).queryByRole('button')).not.toBeInTheDocument()
  })

  it('updates a mock', async () => {
    const calls = fakeApi({ 'GET /mocks/grpc': { body: [local] }, 'PUT /mocks/grpc/get-user': { body: local } })
    renderPage(<GRPCPage />)
    const user = userEvent.setup()
    await screen.findByText('get-user')
    await user.click(within(row('get-user')).getByRole('button', { name: 'Edit' }))
    await user.clear(screen.getByLabelText('Method name (e.g. GetUser or *)'))
    await user.type(screen.getByLabelText('Method name (e.g. GetUser or *)'), 'GetUserV2')
    await user.click(screen.getByRole('button', { name: 'Save' }))

    await waitFor(() => expect(writes(calls)).toHaveLength(1))
    expect(writes(calls)[0]).toEqual({
      method: 'PUT',
      url: '/mocks/grpc/get-user',
      body: { id: 'get-user', method: 'GetUserV2', response: { id: '1' }, delay: '10ms' },
    })
  })

  it('creates a mock and shows why it was refused', async () => {
    const calls = fakeApi({ 'GET /mocks/grpc': { body: [] }, 'POST /mocks/grpc': { status: 400, body: { error: 'grpc protocol not enabled' } } })
    renderPage(<GRPCPage />)
    const user = userEvent.setup()
    await user.click(await screen.findByRole('button', { name: '+ Add Mock' }))
    await user.click(screen.getByRole('button', { name: 'Save' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('grpc protocol not enabled')
    expect(writes(calls)).toEqual([
      { method: 'POST', url: '/mocks/grpc', body: { method: 'GetUser', response: { id: '1', name: 'Alice' } } },
    ])
  })

  it('deletes a mock', async () => {
    const calls = fakeApi({ 'GET /mocks/grpc': { body: [local] }, 'DELETE /mocks/grpc/get-user': { body: { deleted: 'get-user' } } })
    renderPage(<GRPCPage />)
    await screen.findByText('get-user')
    await userEvent.click(within(row('get-user')).getByRole('button', { name: '✕' }))
    await waitFor(() => expect(writes(calls)).toEqual([{ method: 'DELETE', url: '/mocks/grpc/get-user', body: undefined }]))
  })
})
