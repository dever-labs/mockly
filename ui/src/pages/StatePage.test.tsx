import { describe, expect, it } from 'vitest'
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { StatePage } from './StatePage'
import { fakeApi, writes } from '../test/api'
import { renderPage } from '../test/render'

const pack = 'reg.example.com/acme/pay'
const q = `?pack=${encodeURIComponent(pack)}`

const row = (key: string) => screen.getByText(key).parentElement as HTMLElement

describe('StatePage', () => {
  it('shows the local state and hides the switcher without packs', async () => {
    fakeApi({ 'GET /state/namespaces': { body: { namespaces: [] } }, 'GET /state': { body: { authenticated: 'true' } } })
    renderPage(<StatePage />)
    expect(await screen.findByText('authenticated')).toBeInTheDocument()
    expect(within(row('authenticated')).getByText('true')).toBeInTheDocument()
    expect(screen.queryByRole('combobox')).not.toBeInTheDocument()
  })

  it('switches to a pack’s namespace and works in it', async () => {
    const calls = fakeApi({
      'GET /state/namespaces': { body: { namespaces: [pack] } },
      'GET /state': { body: { local_key: 'a' } },
      [`GET /state${q}`]: { body: { cart: '3' } },
      [`POST /state${q}`]: { body: {} },
      [`DELETE /state/cart${q}`]: { body: { deleted: 'cart' } },
    })
    renderPage(<StatePage />)
    const user = userEvent.setup()
    await screen.findByText('local_key')

    await user.selectOptions(await screen.findByRole('combobox'), `pack ${pack}`)
    expect(await screen.findByText('cart')).toBeInTheDocument()
    expect(screen.queryByText('local_key')).not.toBeInTheDocument()
    expect(screen.getByText(`in pack ${pack}`)).toBeInTheDocument()

    await user.type(screen.getByPlaceholderText('key'), 'paid')
    await user.type(screen.getByPlaceholderText('value'), 'yes')
    await user.click(screen.getByRole('button', { name: 'Set' }))
    await user.click(within(row('cart')).getByRole('button', { name: '✕' }))

    await waitFor(() => expect(writes(calls)).toEqual([
      { method: 'POST', url: `/state${q}`, body: { paid: 'yes' } },
      { method: 'DELETE', url: `/state/cart${q}`, body: undefined },
    ]))
  })

  it('sets a local key, and only once a key is typed', async () => {
    const calls = fakeApi({
      'GET /state/namespaces': { body: { namespaces: [] } },
      'GET /state': { body: {} },
      'POST /state': { body: {} },
    })
    renderPage(<StatePage />)
    const user = userEvent.setup()
    expect(await screen.findByText('No state variables set.')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Set' })).toBeDisabled()
    await user.type(screen.getByPlaceholderText('key'), 'a/b')
    await user.click(screen.getByRole('button', { name: 'Set' }))
    await waitFor(() => expect(writes(calls)).toEqual([{ method: 'POST', url: '/state', body: { 'a/b': '' } }]))
    await waitFor(() => expect(screen.getByPlaceholderText('key')).toHaveValue(''))
  })

  it('deletes a key with an encoded name and shows a failure', async () => {
    const calls = fakeApi({
      'GET /state/namespaces': { body: { namespaces: [] } },
      'GET /state': { body: { 'a/b?c': '1' } },
      'DELETE /state/a%2Fb%3Fc': { status: 500, body: { error: 'state store unavailable' } },
    })
    renderPage(<StatePage />)
    await screen.findByText('a/b?c')
    await userEvent.click(within(row('a/b?c')).getByRole('button', { name: '✕' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('state store unavailable')
    expect(writes(calls)).toEqual([{ method: 'DELETE', url: '/state/a%2Fb%3Fc', body: undefined }])
  })
})
