import { useState } from 'react'
import { claimGpu, operateEngine, releaseGpu } from '../api'
import type { Controls } from '../controls'
import { claimOn, isRunning } from '../engines'
import { age, gib } from '../format'
import type { Claim, Engine, Gpu, Host, Snapshot } from '../types'
import { Badge } from './Badge'
import { ClaimDialog } from './ClaimDialog'
import { Notice, Refused } from './Notice'

type Since = (at: string) => number

export function HostCard({ host, snapshot, since, controls }: { host: Host; snapshot: Snapshot; since: Since; controls?: Controls }) {
  const titleId = `host-${host.name}`
  return (
    <section className="card" aria-labelledby={titleId}>
      <div className="title-row">
        <h2 id={titleId}>{host.name}</h2>
        {!host.reachable && (
          <span className="hint">not reachable{host.polled_at && `, last heard from ${age(since(host.polled_at))} ago`}</span>
        )}
      </div>
      {(host.gpus ?? []).map((gpu) => (
        <GpuRow key={gpu.index} host={host} gpu={gpu} snapshot={snapshot} since={since} controls={controls} />
      ))}
      <ul className="rows">
        {(host.engines ?? []).map((engine) => (
          <EngineRow key={engine.name} host={host} engine={engine} since={since} controls={controls} />
        ))}
      </ul>
    </section>
  )
}

function GpuRow({ host, gpu, snapshot, since, controls }: { host: Host; gpu: Gpu; snapshot: Snapshot; since: Since; controls?: Controls }) {
  const [claiming, setClaiming] = useState(false)
  const target = `${host.name}/${gpu.index}`
  const claim = claimOn(host, gpu.index)
  const busy = controls?.busy[target]
  const used = gpu.memory_used_mib
  const total = gpu.memory_total_mib
  return (
    <div className="row gpu">
      <div className="row-line">
        <span className="data">gpu {gpu.index}</span>
        <span>{gpu.name}</span>
        {claim && <Badge state={claim.state === 'held' ? 'claimed' : `claim ${claim.state}`} />}
        {controls && (
          <span className="controls">
            {busy ? (
              <span className="hint">Asking to {busy}…</span>
            ) : claim ? (
              <button type="button" onClick={() => controls.run(target, 'release it', () => releaseGpu(host.name, gpu.index))}>
                Release
              </button>
            ) : (
              <button type="button" onClick={() => setClaiming(true)}>
                Claim…
              </button>
            )}
          </span>
        )}
      </div>
      {used !== undefined && total !== undefined && total > 0 && (
        <div className="row-line data">
          <meter min={0} max={total} value={used} aria-label={`Memory in use on gpu ${gpu.index}`} />
          <span>
            {gib(used)} of {gib(total)} GiB
          </span>
          {gpu.other_mib !== undefined && gpu.other_mib > 0 && <span className="muted">{gib(gpu.other_mib)} not the engines’</span>}
          {gpu.utilization_pct !== undefined && <span className="muted">{Math.round(gpu.utilization_pct)}% busy</span>}
        </div>
      )}
      {claim && <ClaimLines claim={claim} since={since} />}
      {controls && <Refused failure={controls.failed[target]} onDismiss={() => controls.dismiss(target)} />}
      {controls && claiming && (
        <ClaimDialog
          snapshot={snapshot}
          host={host}
          gpu={gpu}
          onClose={() => setClaiming(false)}
          onClaim={(note, grace) => {
            setClaiming(false)
            controls.run(target, 'claim it', () => claimGpu(host.name, gpu.index, note, grace))
          }}
        />
      )}
    </div>
  )
}

function ClaimLines({ claim, since }: { claim: Claim; since: Since }) {
  const stopped = claim.stopped ?? []
  const conflicts = claim.conflicts ?? []
  const remaining = claim.grace_until === undefined ? undefined : -since(claim.grace_until)
  return (
    <>
      <p className="claim">
        <em>claimed</em> {age(since(claim.since))} ago{claim.by && ` by ${claim.by}`}
        {claim.note && <>, “{claim.note}”</>}
        {remaining !== undefined && remaining > 0 && `, waiting up to ${age(remaining)} more for requests to finish`}
        {stopped.length > 0 && `; releasing it starts ${stopped.join(', ')}`}
      </p>
      {conflicts.length > 0 && <Notice>Still running on it, so it is not free: {conflicts.join(', ')}</Notice>}
    </>
  )
}

function EngineRow({ host, engine, since, controls }: { host: Host; engine: Engine; since: Since; controls?: Controls }) {
  const target = `${host.name}/${engine.name}`
  const busy = controls?.busy[target]
  const verb = isRunning(engine.state) ? 'stop' : 'start'
  const gpus = engine.gpus ?? []
  const change = engine.last_change
  return (
    <li className="row">
      <div className="row-line">
        <strong>{engine.name}</strong>
        <Badge state={engine.state} />
        {engine.since && <span className="data muted">{age(since(engine.since))}</span>}
        <span className="data muted">{gpus.length === 0 ? 'no gpu' : `gpu ${gpus.join(', ')}`}</span>
        {controls && engine.state !== 'unknown' && (
          <span className="controls">
            {busy ? (
              <span className="hint">Asking to {busy}…</span>
            ) : (
              <button type="button" onClick={() => controls.run(target, `${verb} it`, () => operateEngine(host.name, engine.name, verb))}>
                {verb === 'start' ? 'Start' : 'Stop'}
              </button>
            )}
          </span>
        )}
      </div>
      {change && (
        <p className="hint">
          last {change.verb} {age(since(change.when))} ago{change.by && ` by ${change.by}`}
          {change.why && <>: {change.why}</>}
        </p>
      )}
      {controls && <Refused failure={controls.failed[target]} onDismiss={() => controls.dismiss(target)} />}
    </li>
  )
}
