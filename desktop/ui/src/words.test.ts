import assert from 'node:assert/strict'
import { test } from 'node:test'
import type { ClientState } from './types'
import { changeLink, inWords } from './words.ts'

test('only a 401 is about the key', () => {
  const refused = (hub_answer: number, detail: string) => inWords({ state: 'key refused', hub_answer, detail } as ClientState)
  assert.match(refused(401, 'the hub answered 401: invalid API key').advice, /Check your key/)
  for (const code of [200, 404, 500, 502]) {
    const said = `the hub answered ${code}`
    const words = refused(code, said)
    assert.doesNotMatch(words.title + words.advice, /key refused|check your key/i)
    assert.equal(words.detail, said)
  }
})

test('only what the form can correct points at it', () => {
  const points = (state: string, hub_answer?: number) => inWords({ state, hub_answer, detail: '' } as ClientState).advice.includes(changeLink)
  assert.ok(points('share not found'))
  assert.ok(points('key refused', 401))
  assert.ok(!points('key refused', 404))
  for (const state of ['not granted', 'connecting', 'hub unreachable', 'connected']) assert.ok(!points(state), state)
})
