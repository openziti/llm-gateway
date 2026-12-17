import type { Claim, Host, Snapshot } from './types'

// states in which an engine is not running. any other, one this page has never
// heard of included, is taken as running.
const down = new Set(['stopped', 'claimed', 'failed', 'unknown'])

export const isRunning = (state: string) => !down.has(state)

// an endpoint in one of these is answering requests now.
const serving = new Set(['ready', 'healthy'])

export interface ClaimPreview {
  stops: string[] // the engines that will stop
  strands: string[] // the models left with nothing serving them
}

// previewClaim reads from the snapshot what claiming a GPU will do. it is a
// warning and nothing more: what happens is the hub's and the harness's to
// decide. an engine or endpoint that is stopped, claimed, loading, or
// unhealthy cannot take over, so it does not count as serving.
export function previewClaim(snapshot: Snapshot, host: Host, gpu: number): ClaimPreview {
  const stopping = (host.engines ?? []).filter((engine) => (engine.gpus ?? []).includes(gpu) && isRunning(engine.state))
  const losing = new Set(stopping.flatMap((engine) => engine.endpoints ?? []))
  const states = new Map((snapshot.endpoints ?? []).map((endpoint) => [endpoint.name, endpoint.state]))
  const strands = (snapshot.models ?? []).filter((model) => {
    const pool = model.pool ?? []
    const remains = pool.some((name) => !losing.has(name) && serving.has(states.get(name) ?? ''))
    return pool.some((name) => losing.has(name)) && !remains
  })
  return { stops: stopping.map((engine) => engine.name), strands: strands.map((model) => model.id) }
}

export const claimOn = (host: Host, gpu: number): Claim | undefined => (host.claims ?? []).find((claim) => claim.gpu === gpu)
