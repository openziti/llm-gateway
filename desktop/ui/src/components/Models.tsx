import { count, duration } from '../format'
import { lastHour } from '../lastHour'
import type { Snapshot, Window } from '../types'
import { Badge } from './Badge'

// Models lists the lab's models with their last hour, then any hosted ones that
// were used in it.
export function Models({ snapshot, window, allowed }: { snapshot: Snapshot; window?: Window; allowed: string[] }) {
  const models = snapshot.models ?? []
  const series = new Map((window?.models ?? []).map((entry) => [entry.name, entry.buckets ?? []]))
  const states = new Map((snapshot.endpoints ?? []).map((endpoint) => [endpoint.name, endpoint.state]))
  const hosted = [...series.keys()].filter((name) => !models.some((model) => model.id === name))
  // marking every row would say nothing.
  const restricted = models.some((model) => !allowed.includes(model.id))
  const numbers = (name: string) => {
    const hour = lastHour(series.get(name) ?? [])
    const shown = (value: number | undefined, write: (value: number) => string) => (value === undefined ? '–' : write(value))
    return (
      <>
        <td className="number">{count(hour.requests)}</td>
        <td className={`number ${hour.errors > 0 ? 'bad' : ''}`}>{count(hour.errors)}</td>
        <td className="number">{shown(hour.duration, duration)}</td>
        <td className="number">{shown(hour.firstToken, duration)}</td>
        <td className="number">{shown(hour.tokensPerSecond, (rate) => rate.toFixed(1))}</td>
        <td className="number">{hour.tokens ? `${count(hour.tokens.prompt)} / ${count(hour.tokens.completion)}` : '–'}</td>
      </>
    )
  }
  return (
    <section className="card" aria-labelledby="models-title">
      <h2 id="models-title">Models, and the last hour</h2>
      <div className="scroll">
        <table>
          <thead>
            <tr>
              <th>Model</th>
              <th>Served by</th>
              <th className="number">Requests</th>
              <th className="number">Errors</th>
              <th className="number">Mean time</th>
              <th className="number">First token</th>
              <th className="number">Tokens/s</th>
              <th className="number">Tokens in / out</th>
            </tr>
          </thead>
          <tbody>
            {models.map((model) => (
              <tr key={model.id}>
                <td>
                  {model.id}
                  {!model.servable && <span className="tag bad">nothing serving</span>}
                  {restricted && allowed.includes(model.id) && <span className="tag">your key</span>}
                </td>
                <td>
                  {(model.pool ?? []).map((name) => (
                    <span key={name} className="member">
                      {name} <Badge state={states.get(name) ?? 'unknown'} />
                    </span>
                  ))}
                </td>
                {numbers(model.id)}
              </tr>
            ))}
            {hosted.map((name) => (
              <tr key={name}>
                <td>{name}</td>
                <td className="muted">not in the lab’s catalog</td>
                {numbers(name)}
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </section>
  )
}
