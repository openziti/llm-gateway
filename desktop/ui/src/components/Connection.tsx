import { clock, duration } from '../format'
import type { ClientState } from '../types'
import { changeLink, inWords } from '../words'
import { Badge } from './Badge'
import { Copy } from './Copy'
import { DesktopSwitches } from './DesktopSwitches'

// Connection is what every level sees: where the client stands, the door's
// address, the models the key may use, and what came through the door. onChange
// opens the setup form, and is left out while it is open.
export function Connection({ client, onChange, onSettingsSaved }: {
  client: ClientState
  onChange?: () => void
  onSettingsSaved: () => void
}) {
  const words = inWords(client)
  const requests = client.door.requests.toReversed()
  return (
    <>
      <section className="card" aria-labelledby="connection-title">
        <h2 id="connection-title">{words.title}</h2>
        <p role="status">{words.advice}</p>
        {words.detail && <p className="said">{words.detail}</p>}
        <dl className="facts">
          <dt>Address for assistants</dt>
          <dd>
            <code>{client.door.url}</code> <Copy text={client.door.url} label="Copy the address" />
            <p className="hint">An assistant needs this address and a key of its own, which the hub’s owner gives you. It may be the same key.</p>
          </dd>
          {client.level && (
            <>
              <dt>This window’s key</dt>
              <dd>
                {client.name && <span className="data">{client.name}, </span>}
                <span className="data">{client.level}</span>
              </dd>
              <dt>Models it may use</dt>
              <dd>
                {client.models.length === 0 ? (
                  'None.'
                ) : (
                  <ul className="names">
                    {client.models.map((model) => (
                      <li key={model}>{model}</li>
                    ))}
                  </ul>
                )}
              </dd>
            </>
          )}
        </dl>
        {onChange && (
          <button type="button" className="link change" onClick={onChange}>
            {changeLink}
          </button>
        )}
        <DesktopSwitches settings={client.settings} onSaved={onSettingsSaved} />
      </section>
      <section className="card" aria-labelledby="door-title">
        <h2 id="door-title">Through this machine’s door</h2>
        {requests.length === 0 ? (
          <p className="hint">Nothing yet. Requests from assistants on this machine show here.</p>
        ) : (
          <div className="scroll">
            <table>
              <thead>
                <tr>
                  <th>Time</th>
                  <th>Route</th>
                  <th>Answer</th>
                  <th>Ended</th>
                  <th className="number">Took</th>
                </tr>
              </thead>
              <tbody>
                {requests.map((request, index) => (
                  <tr key={requests.length - index}>
                    <td>{clock(request.at)}</td>
                    <td>
                      {request.method} {request.path}
                    </td>
                    <td className={request.status >= 400 ? 'bad' : undefined}>{request.status || 'none'}</td>
                    <td>
                      <Badge state={request.ended} />
                    </td>
                    <td className="number">{duration(request.duration_s)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>
    </>
  )
}
