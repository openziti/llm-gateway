import { useRef, useState, type KeyboardEvent } from 'react'
import { Badge } from './components/Badge'
import { Connection } from './components/Connection'
import { Lab } from './components/Lab'
import { Notice } from './components/Notice'
import { Requests } from './components/Requests'
import { Setup } from './components/Setup'
import { useControls } from './controls'
import { useFeed, useRead } from './poll'
import type { Action, ClientState, Snapshot, Window } from './types'
import { isNewer } from './version'

// App shows the views the key's level has, as the client reports it. it decides
// nothing about access: the hub leaves out what a level may not see, and
// refuses what it may not do.
export function App() {
  const [wake, setWake] = useState(0)
  const [chosen, setChosen] = useState('connection')
  const [changing, setChanging] = useState(false)
  const again = () => setWake((n) => n + 1)
  const client = useRead<ClientState>('/api/state', true, wake)
  const level = client.data?.level ?? ''
  const root = level === 'root'
  const reads = root || level === 'read-only'
  const snapshot = useRead<Snapshot>('/api/hub/snapshot', reads, wake)
  const window = useRead<Window>('/api/hub/window', reads, wake)
  const feed = useFeed(root, wake)
  const actions = useRead<{ actions?: Action[] }>('/api/hub/actions', root, wake)
  const controls = useControls(again)

  if (!client.data) {
    return <main>{client.error ? <Notice>{client.error.message}</Notice> : <p className="hint">Opening…</p>}</main>
  }
  const state = client.data
  const views = ['connection', ...(reads ? ['lab'] : []), ...(root ? ['requests'] : [])]
  // while the hub is away only the connection is left, and the choice waits.
  const view = views.includes(chosen) ? chosen : 'connection'
  const settingUp = state.state === 'not set up' || state.state === 'no zrok environment'
  return (
    <main>
      <header>
        <h1>llm-gateway</h1>
        <Badge state={state.state} />
        {level && <span className="badge">{level}</span>}
      </header>
      {client.error && <Notice>{client.error.message}. What is shown is from before. Is it still running?</Notice>}
      {isNewer(state.hub_version, state.client_version) && (
        <p className="newer">
          The hub ({state.hub_version}) is newer than this client ({state.client_version}), and may show things this window does not explain.
        </p>
      )}
      {views.length > 1 && <Tabs views={views} view={view} onChoose={setChosen} />}
      <div role={views.length > 1 ? 'tabpanel' : undefined} id="view" aria-labelledby={views.length > 1 ? `tab-${view}` : undefined}>
        {view === 'connection' && (settingUp || changing) && (
          <Setup client={state} onSaved={again} onClose={settingUp ? undefined : () => setChanging(false)} />
        )}
        {view === 'connection' && (
          <Connection client={state} onChange={settingUp || changing ? undefined : () => setChanging(true)} onSettingsSaved={again} />
        )}
        {view === 'lab' && <Lab snapshot={snapshot} window={window} allowed={state.models} controls={root ? controls : undefined} />}
        {view === 'requests' && <Requests feed={feed} actions={actions} />}
      </div>
    </main>
  )
}

function Tabs({ views, view, onChoose }: { views: string[]; view: string; onChoose: (view: string) => void }) {
  const strip = useRef<HTMLDivElement>(null)
  const move = (event: KeyboardEvent) => {
    const step = { ArrowRight: 1, ArrowLeft: -1 }[event.key]
    if (!step) return
    const next = views[(views.indexOf(view) + step + views.length) % views.length]
    onChoose(next)
    strip.current?.querySelector<HTMLButtonElement>(`#tab-${next}`)?.focus()
  }
  return (
    <div className="tabs" role="tablist" ref={strip} onKeyDown={move}>
      {views.map((name) => (
        <button
          key={name}
          type="button"
          role="tab"
          id={`tab-${name}`}
          aria-controls="view"
          aria-selected={name === view}
          tabIndex={name === view ? 0 : -1}
          onClick={() => onChoose(name)}
        >
          {name[0].toUpperCase() + name.slice(1)}
        </button>
      ))}
    </div>
  )
}
