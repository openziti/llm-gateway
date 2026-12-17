import assert from 'node:assert/strict'
import { test } from 'node:test'
import { previewClaim } from './engines.ts'
import type { Host, Snapshot } from './types'

// the lab of the spec's walk-through: one model on two hosts, with the state of
// the 3090's engine to choose.
function lab(other: string, own = 'ready'): [Snapshot, Host] {
  const host: Host = {
    name: 'box-5090',
    reachable: true,
    engines: [
      { name: 'qwen', gpus: [0], state: own, endpoints: ['5090'] },
      { name: 'whisper', gpus: [1], state: 'running', endpoints: [] },
    ],
  }
  const snapshot: Snapshot = {
    version: '',
    started_at: '',
    uptime_s: 0,
    in_flight: 0,
    endpoints: [
      { name: '5090', state: own },
      { name: '3090', state: other },
    ],
    models: [
      { id: 'qwen3.8-27b', pool: ['3090', '5090'], servable: true },
      { id: 'elsewhere', pool: ['3090'], servable: true },
    ],
    hosts: [host],
  }
  return [snapshot, host]
}

test('a model whose other endpoint serves now is not left with nothing', () => {
  for (const state of ['ready', 'healthy']) {
    assert.deepEqual(previewClaim(...lab(state), 0), { stops: ['qwen'], strands: [] })
  }
})

test('an endpoint that is not serving now does not count', () => {
  for (const state of ['stopped', 'claimed', 'loading', 'draining', 'failed', 'unhealthy', 'unresponsive', 'never heard of']) {
    assert.deepEqual(previewClaim(...lab(state), 0), { stops: ['qwen'], strands: ['qwen3.8-27b'] }, state)
  }
})

test('only the engines running on that gpu stop', () => {
  assert.deepEqual(previewClaim(...lab('stopped'), 1), { stops: ['whisper'], strands: [] })
  assert.deepEqual(previewClaim(...lab('stopped', 'stopped'), 0), { stops: [], strands: [] })
  assert.deepEqual(previewClaim(...lab('stopped', 'never heard of'), 0), { stops: ['qwen'], strands: ['qwen3.8-27b'] })
})

test('a hub that leaves lists out is survived', () => {
  const [snapshot, host] = lab('ready')
  assert.deepEqual(previewClaim({ ...snapshot, endpoints: undefined, models: undefined }, { ...host, engines: undefined }, 0), {
    stops: [],
    strands: [],
  })
})
