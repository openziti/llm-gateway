import type { Controls } from '../controls'
import { age } from '../format'
import type { Read } from '../poll'
import type { Snapshot, Window } from '../types'
import { HostCard } from './HostCard'
import { Models } from './Models'
import { Notice } from './Notice'

// Lab draws the hub's snapshot and its last hour. controls are there for root
// alone; the hub is what decides.
export function Lab({ snapshot, window, allowed, controls }: { snapshot: Read<Snapshot>; window: Read<Window>; allowed: string[]; controls?: Controls }) {
  const lab = snapshot.data
  const error = snapshot.error ?? window.error
  // ages are taken on the hub's clock, which need not agree with this one.
  const now = lab ? Date.parse(lab.started_at) / 1000 + lab.uptime_s : 0
  const since = (at: string) => now - Date.parse(at) / 1000
  return (
    <>
      {error && <Notice>The hub could not be read, so this may be out of date: {error.message}</Notice>}
      {!lab && !error && <p className="hint">Reading the hub…</p>}
      {lab && (
        <>
          <p className="data strip">
            hub {lab.version} · up {age(lab.uptime_s)} · {lab.in_flight} in flight
          </p>
          {(lab.hosts ?? []).length === 0 && <p className="hint">This hub has no inference hosts to report on, only the models below.</p>}
          {(lab.hosts ?? []).map((host) => (
            <HostCard key={host.name} host={host} snapshot={lab} since={since} controls={controls} />
          ))}
          <Models snapshot={lab} window={window.data} allowed={allowed} />
        </>
      )}
    </>
  )
}
