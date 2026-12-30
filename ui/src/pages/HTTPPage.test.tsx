import { describe, expect, it } from 'vitest'
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { HTTPPage } from './HTTPPage'
import { fakeApi, writes } from '../test/api'
import { renderPage } from '../test/render'
import type { HTTPMock } from '../types'

const local: HTTPMock = {
  id: 'users/list',
  request: { method: 'GET', path: '/users', query: { page: '1' } },
  response: { status: 200, delay: '50ms' },
}
const fromPack: HTTPMock = {
  id: 'charge',
  source: 'reg.example.com/acme/pay',
  effective_path: '/pay/charge',
  request: { method: 'POST', path: '/charge', path_prefix: '/pay' },
  response: { status: 402 },
}

const row = (id: string) => screen.getByText(id).parentElement as HTMLElement

describe('HTTPPage', () => {
  it('lists the mocks, a pack’s with its effective path and read-only', async () => {
    fakeApi({ 'GET /mocks/http': { body: [local, fromPack] } })
    renderPage(<HTTPPage />)

    expect(await screen.findByText('users/list')).toBeInTheDocument()
    expect(within(row('users/list')).getByText('/users')).toBeInTheDocument()
    expect(within(row('users/list')).getByText('?page=1')).toBeInTheDocument()
    expect(within(row('users/list')).getByText('50ms')).toBeInTheDocument()
    expect(within(row('users/list')).getByRole('button', { name: 'Edit' })).toBeInTheDocument()

    const pack = row('charge')
    expect(within(pack).getByText('/pay/charge')).toBeInTheDocument()
    expect(within(pack).getByText('402')).toBeInTheDocument()
    expect(within(pack).getByText('pack reg.example.com/acme/pay · read-only')).toBeInTheDocument()
    expect(within(pack).queryByRole('button')).not.toBeInTheDocument()
  })

  it('says when there are no mocks', async () => {
    fakeApi({ 'GET /mocks/http': { body: [] } })
    renderPage(<HTTPPage />)
    expect(await screen.findByText(/No HTTP mocks configured/)).toBeInTheDocument()
  })

  it('creates a mock', async () => {
    const calls = fakeApi({ 'GET /mocks/http': { body: [] }, 'POST /mocks/http': { status: 201, body: {} } })
    renderPage(<HTTPPage />)
    const user = userEvent.setup()

    await user.click(await screen.findByRole('button', { name: '+ Add Mock' }))
    await user.selectOptions(screen.getByLabelText('Method'), 'POST')
    await user.clear(screen.getByLabelText('Path'))
    await user.type(screen.getByLabelText('Path'), '/orders')
    await user.clear(screen.getByLabelText('Status Code'))
    await user.type(screen.getByLabelText('Status Code'), '201')
    await user.click(screen.getByRole('button', { name: 'Save' }))

    await waitFor(() => expect(writes(calls)).toHaveLength(1))
    expect(writes(calls)[0]).toEqual({
      method: 'POST',
      url: '/mocks/http',
      body: {
        request: { method: 'POST', path: '/orders' },
        response: { status: 201, headers: { 'Content-Type': 'application/json' }, body: '{"ok":true}' },
      },
    })
    await waitFor(() => expect(screen.queryByText('Configure Mock')).not.toBeInTheDocument())
  })

  it('updates a mock by its encoded id', async () => {
    const calls = fakeApi({ 'GET /mocks/http': { body: [local] }, 'PUT /mocks/http/users%2Flist': { body: local } })
    renderPage(<HTTPPage />)
    const user = userEvent.setup()

    await screen.findByText('users/list')
    await user.click(within(row('users/list')).getByRole('button', { name: 'Edit' }))
    await user.clear(screen.getByLabelText('Status Code'))
    await user.type(screen.getByLabelText('Status Code'), '503')
    await user.click(screen.getByRole('button', { name: 'Save' }))

    await waitFor(() => expect(writes(calls)).toHaveLength(1))
    expect(writes(calls)[0]).toMatchObject({
      method: 'PUT',
      url: '/mocks/http/users%2Flist',
      body: { id: 'users/list', response: { status: 503 } },
    })
  })

  it('deletes a mock', async () => {
    const calls = fakeApi({ 'GET /mocks/http': { body: [local] }, 'DELETE /mocks/http/users%2Flist': { body: { deleted: 'users/list' } } })
    renderPage(<HTTPPage />)
    await screen.findByText('users/list')
    await userEvent.click(within(row('users/list')).getByRole('button', { name: '✕' }))
    await waitFor(() => expect(writes(calls)).toEqual([{ method: 'DELETE', url: '/mocks/http/users%2Flist', body: undefined }]))
  })

  it('shows why a save failed and keeps the form open', async () => {
    fakeApi({ 'GET /mocks/http': { body: [] }, 'POST /mocks/http': { status: 400, body: { error: 'request.path is required' } } })
    renderPage(<HTTPPage />)
    const user = userEvent.setup()
    await user.click(await screen.findByRole('button', { name: '+ Add Mock' }))
    await user.click(screen.getByRole('button', { name: 'Save' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('request.path is required')
    expect(screen.getByText('Configure Mock')).toBeInTheDocument()
  })

  it('shows why the mocks could not be loaded', async () => {
    fakeApi({ 'GET /mocks/http': { status: 500, body: { error: 'http protocol not enabled' } } })
    renderPage(<HTTPPage />)
    expect(await screen.findByRole('alert')).toHaveTextContent('http protocol not enabled')
  })
})
