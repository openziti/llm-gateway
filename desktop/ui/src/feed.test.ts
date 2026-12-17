import assert from 'node:assert/strict'
import { test } from 'node:test'
import { emptyFeed, extend } from './feed.ts'
import type { FeedRequest } from './types'

const request = (seq: number) => ({ seq }) as FeedRequest
const drawn = (feed: typeof emptyFeed) => feed.lines.map((line) => line.request?.seq ?? 'gap')

test('a gap is a line where it happened, before what came after it', () => {
  let feed = extend(emptyFeed, { requests: [request(1), request(2)], next: 'a-2', gap: false })
  feed = extend(feed, { requests: [], next: 'a-2', gap: false })
  feed = extend(feed, { requests: [request(1)], next: 'b-1', gap: true })
  assert.deepEqual(drawn(feed), [1, 2, 'gap', 1])
  assert.equal(new Set(feed.lines.map((line) => line.id)).size, 4)
})

test('a restarted hub with nothing to show yet is still a gap', () => {
  const feed = extend(emptyFeed, { next: 'b-0', gap: true })
  assert.deepEqual(drawn(feed), ['gap'])
})

test('the list is bounded and keeps the newest', () => {
  const requests = Array.from({ length: 700 }, (_, i) => request(i))
  const feed = extend(emptyFeed, { requests, next: 'a', gap: false })
  assert.equal(feed.lines.length, 500)
  assert.equal(feed.lines.at(-1)?.request?.seq, 699)
})
