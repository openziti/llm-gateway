import assert from 'node:assert/strict'
import { test } from 'node:test'
import { isNewer } from './version.ts'

test('only a newer release is newer', () => {
  for (const [hub, client, want] of [
    ['v0.10.0', 'v0.9.9', true],
    ['v1.0.0', 'v0.9.0', true],
    ['v0.2.1', 'v0.2.0', true],
    ['v0.2.0', 'v0.2.0', false],
    ['v0.2.0', 'v0.3.0', false],
    ['', 'v0.2.0', false],
    ['v0.2.0', '', false],
    ['v0.1.x [developer build]', 'v0.0.1', false],
  ] as const) {
    assert.equal(isNewer(hub, client), want, `${hub} against ${client}`)
  }
})
