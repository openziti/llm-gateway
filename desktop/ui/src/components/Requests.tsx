import type { Feed } from '../feed'
import { clock, count, duration } from '../format'
import type { Read } from '../poll'
import type { Action } from '../types'
import { Badge } from './Badge'
import { Notice } from './Notice'

// Requests is root's: every request the hub completed, and everything done to
// the lab through it, newest first.
export function Requests({ feed, actions }: { feed: Read<Feed>; actions: Read<{ actions?: Action[] }> }) {
  const error = feed.error ?? actions.error
  const lines = (feed.data?.lines ?? []).toReversed()
  const log = (actions.data?.actions ?? []).toReversed()
  return (
    <>
      {error && <Notice>The hub could not be read, so this may be out of date: {error.message}</Notice>}
      <section className="card" aria-labelledby="feed-title">
        <h2 id="feed-title">Requests</h2>
        {lines.length === 0 ? (
          <p className="hint">None since the hub started.</p>
        ) : (
          <div className="scroll tall">
            <table>
              <thead>
                <tr>
                  <th>Time</th>
                  <th>Key</th>
                  <th>Model</th>
                  <th>Served by</th>
                  <th className="number">Tokens in / out</th>
                  <th className="number">First token</th>
                  <th className="number">Tokens/s</th>
                  <th className="number">Took</th>
                  <th>Error</th>
                </tr>
              </thead>
              <tbody>
                {lines.map(({ id, request }) =>
                  request === undefined ? (
                    <tr key={id} className="gap">
                      <td colSpan={9}>Some requests were missed here: the hub restarted, or had more than it keeps.</td>
                    </tr>
                  ) : (
                    <tr key={id}>
                      <td>{clock(request.at)}</td>
                      <td>{request.key || '–'}</td>
                      <td>{request.model}</td>
                      <td>{request.endpoint || request.provider}</td>
                      <td className="number">
                        {request.prompt_tokens === undefined ? '–' : count(request.prompt_tokens)} /{' '}
                        {request.completion_tokens === undefined ? '–' : count(request.completion_tokens)}
                      </td>
                      <td className="number">{request.ttft_s === undefined ? '–' : duration(request.ttft_s)}</td>
                      <td className="number">{request.tokens_per_s === undefined ? '–' : request.tokens_per_s.toFixed(1)}</td>
                      <td className="number">{duration(request.duration_s)}</td>
                      <td className="bad">{request.error_type}</td>
                    </tr>
                  ),
                )}
              </tbody>
            </table>
          </div>
        )}
      </section>
      <section className="card" aria-labelledby="actions-title">
        <h2 id="actions-title">Actions</h2>
        {log.length === 0 ? (
          <p className="hint">Nothing has been started, stopped, claimed, or released through the hub since it started.</p>
        ) : (
          <ol className="rail">
            {log.map((action, index) => (
              <li key={log.length - index}>
                <span>
                  <em>{action.verb}</em> {action.target}
                  {action.by && ` by ${action.by}`}
                  {action.why && <>, “{action.why}”</>} <Badge state={action.outcome} />
                  {action.error && <span className="said"> {action.error}</span>}
                </span>
                <time className="data muted" dateTime={action.at}>
                  {clock(action.at)}
                </time>
              </li>
            ))}
          </ol>
        )}
      </section>
    </>
  )
}
