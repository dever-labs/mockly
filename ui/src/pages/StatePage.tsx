import { useState } from 'react'
import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query'
import { getState, setState, deleteStateKey, getStateNamespaces } from '../api/client'
import { PageShell } from '../components/PageShell'
import { Button } from '../components/Button'
import { ErrorText } from '../components/ErrorText'

export function StatePage() {
  const qc = useQueryClient()
  // '' is the state of the local config's mocks; each pack has a namespace
  // of its own, which shares nothing with it.
  const [pack, setPack] = useState('')
  const { data: namespaces } = useQuery({ queryKey: ['state-namespaces'], queryFn: getStateNamespaces, refetchInterval: 10000 })
  const packs = namespaces?.namespaces ?? []
  const { data: state = {}, isLoading, error: loadError } = useQuery({
    queryKey: ['state', pack],
    queryFn: () => getState(pack),
    refetchInterval: 3000,
  })

  const [newKey, setNewKey] = useState('')
  const [newVal, setNewVal] = useState('')

  const set = useMutation({
    mutationFn: (data: Record<string, string>) => setState(data, pack),
    onSuccess: () => { qc.invalidateQueries({ queryKey: ['state'] }); setNewKey(''); setNewVal('') },
  })
  const del = useMutation({
    mutationFn: (key: string) => deleteStateKey(key, pack),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['state'] }),
  })

  return (
    <PageShell title="Runtime State">
      {isLoading && <p className="text-zinc-500 text-sm">Loading...</p>}
      <ErrorText errors={[loadError, set.error, del.error]} />

      {packs.length > 0 && (
        <label className="mb-4 flex items-center gap-2">
          <span className="text-xs text-zinc-500">Namespace</span>
          <select
            className="bg-zinc-800 border border-zinc-700 rounded px-2 py-1.5 text-sm text-zinc-200 font-mono"
            value={pack}
            onChange={(e) => setPack(e.target.value)}
          >
            <option value="">local config</option>
            {packs.map((p) => (
              <option key={p} value={p}>pack {p}</option>
            ))}
          </select>
          <span className="text-xs text-zinc-600">
            Each pack keeps its own state, separate from your config's and from other packs'.
          </span>
        </label>
      )}

      <div className="mb-6 rounded-xl border border-zinc-800 bg-zinc-900 p-5">
        <h3 className="text-sm font-semibold text-zinc-400 mb-3">
          Set state variable{pack && <span className="font-mono text-sky-300"> in pack {pack}</span>}
        </h3>
        <div className="flex gap-2">
          <input
            placeholder="key"
            className="bg-zinc-800 border border-zinc-700 rounded px-2 py-1.5 text-sm text-zinc-200 font-mono flex-1"
            value={newKey}
            onChange={(e) => setNewKey(e.target.value)}
          />
          <input
            placeholder="value"
            className="bg-zinc-800 border border-zinc-700 rounded px-2 py-1.5 text-sm text-zinc-200 font-mono flex-1"
            value={newVal}
            onChange={(e) => setNewVal(e.target.value)}
          />
          <Button onClick={() => set.mutate({ [newKey]: newVal })} disabled={!newKey}>Set</Button>
        </div>
        <p className="text-xs text-zinc-600 mt-2">
          State variables can be used in mock conditions (e.g. fire a mock only when <code className="text-zinc-400">authenticated=true</code>).
        </p>
      </div>

      <div className="space-y-2">
        {Object.entries(state).map(([k, v]) => (
          <div key={k} className="flex items-center gap-3 rounded-lg border border-zinc-800 bg-zinc-900 px-4 py-3">
            <span className="font-mono text-sm text-violet-400 flex-1">{k}</span>
            <span className="font-mono text-sm text-zinc-300 flex-1">{v}</span>
            <Button size="sm" variant="danger" onClick={() => del.mutate(k)}>✕</Button>
          </div>
        ))}
        {Object.keys(state).length === 0 && !isLoading && (
          <p className="text-zinc-600 text-sm text-center py-8">No state variables set.</p>
        )}
      </div>
    </PageShell>
  )
}
