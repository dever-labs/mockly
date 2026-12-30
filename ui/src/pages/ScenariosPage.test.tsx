import { describe, expect, it } from 'vitest'
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ScenariosPage } from './ScenariosPage'
import { fakeApi, writes } from '../test/api'
import { renderPage } from '../test/render'
import type { Scenario } from '../types'

const pack = 'reg.example.com/acme/pay'
// A local scenario and a pack's with the same id: they are different
// scenarios, told apart by the pack.
const local: Scenario = { id: 'outage', name: 'local-outage', description: 'Everything is down', patches: [{ mock_id: 'm1', status: 503 }] }
const fromPack: Scenario = { id: 'outage', name: 'pack-outage', source: pack }

const row = (name: string) => screen.getByText(name).parentElement as HTMLElement

function api(active: string[], extra = {}) {
  return fakeApi({
    'GET /scenarios': { body: [local, fromPack] },
    'GET /scenarios/active': { body: { active, scenarios: [] } },
    ...extra,
  })
}

describe('ScenariosPage', () => {
  it('marks active the scenario the active list names, a pack’s as <source>/<id>', async () => {
    api([`${pack}/outage`])
    renderPage(<ScenariosPage />)
    await screen.findByText('local-outage')
    await waitFor(() => expect(within(row('pack-outage')).getByText('active')).toBeInTheDocument())
    expect(within(row('local-outage')).getByText('inactive')).toBeInTheDocument()
    expect(within(row('local-outage')).getByText('1 patches')).toBeInTheDocument()
    expect(screen.getByText('Everything is down')).toBeInTheDocument()
  })

  it('lets a pack’s scenario be switched but not edited', async () => {
    api([])
    renderPage(<ScenariosPage />)
    await screen.findByText('pack-outage')
    const r = within(row('pack-outage'))
    expect(r.getByText(`pack ${pack} · read-only`)).toBeInTheDocument()
    expect(r.getByRole('button', { name: 'Activate' })).toBeInTheDocument()
    expect(r.queryByRole('button', { name: 'Edit' })).not.toBeInTheDocument()
    expect(r.queryByRole('button', { name: '✕' })).not.toBeInTheDocument()
  })

  it('activates a pack’s scenario with ?pack=', async () => {
    const calls = api([], { [`POST /scenarios/outage/activate?pack=${encodeURIComponent(pack)}`]: { body: { activated: 'outage', active: [] } } })
    renderPage(<ScenariosPage />)
    await screen.findByText('pack-outage')
    await userEvent.click(within(row('pack-outage')).getByRole('button', { name: 'Activate' }))
    await waitFor(() => expect(writes(calls)).toEqual([
      { method: 'POST', url: '/scenarios/outage/activate?pack=reg.example.com%2Facme%2Fpay', body: undefined },
    ]))
  })

  it('deactivates a local scenario without ?pack=', async () => {
    const calls = api(['outage'], { 'POST /scenarios/outage/deactivate': { body: { deactivated: 'outage', active: [] } } })
    renderPage(<ScenariosPage />)
    await screen.findByText('local-outage')
    await userEvent.click(await within(row('local-outage')).findByRole('button', { name: 'Deactivate' }))
    await waitFor(() => expect(writes(calls)).toEqual([{ method: 'POST', url: '/scenarios/outage/deactivate', body: undefined }]))
  })

  it('creates a scenario', async () => {
    const calls = api([], { 'POST /scenarios': { status: 201, body: {} } })
    renderPage(<ScenariosPage />)
    const user = userEvent.setup()
    await user.click(await screen.findByRole('button', { name: '+ Add Scenario' }))
    await user.clear(screen.getByLabelText('Name'))
    await user.type(screen.getByLabelText('Name'), 'slow')
    await user.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(writes(calls)).toEqual([
      { method: 'POST', url: '/scenarios', body: { name: 'slow', description: '', patches: [] } },
    ]))
  })

  it('deletes a local scenario', async () => {
    const calls = api([], { 'DELETE /scenarios/outage': { body: { deleted: 'outage' } } })
    renderPage(<ScenariosPage />)
    await screen.findByText('local-outage')
    await userEvent.click(within(row('local-outage')).getByRole('button', { name: '✕' }))
    await waitFor(() => expect(writes(calls)).toEqual([{ method: 'DELETE', url: '/scenarios/outage', body: undefined }]))
  })

  it('shows the 409 when the scenario edited turns out to be read-only', async () => {
    // E.g. the local scenario was removed from the config and a pack's with
    // the same id is all that is left: the API refuses the change.
    const error = `scenario "outage" comes from pack ${pack} and is read-only`
    const calls = api([], { 'PUT /scenarios/outage': { status: 409, body: { error } } })
    renderPage(<ScenariosPage />)
    const user = userEvent.setup()
    await screen.findByText('local-outage')
    await user.click(within(row('local-outage')).getByRole('button', { name: 'Edit' }))
    await user.type(screen.getByLabelText('Description'), '!')
    await user.click(screen.getByRole('button', { name: 'Save' }))

    expect(await screen.findByRole('alert')).toHaveTextContent(error)
    expect(writes(calls)).toEqual([{
      method: 'PUT',
      url: '/scenarios/outage',
      body: { ...local, description: 'Everything is down!' },
    }])
    // The form stays open with the change, so it is not lost.
    expect(screen.getByLabelText('Description')).toHaveValue('Everything is down!')
  })
})
