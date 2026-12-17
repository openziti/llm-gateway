import type { FeedRequest, RequestPage } from './types'

// Line is one line of the feed: a request, or the place where the hub said
// that some were missed.
export type Line = { id: number; request: FeedRequest } | { id: number; request?: undefined }

export interface Feed {
  lines: Line[] // oldest first
  made: number // how many lines there have ever been, for their ids
}

export const emptyFeed: Feed = { lines: [], made: 0 }

const kept = 500

// extend adds what a read brought. a sequence starts over when the hub
// restarts, so a line's id is the page's own.
export function extend(feed: Feed, page: RequestPage): Feed {
  const requests = page.requests ?? []
  if (requests.length === 0 && !page.gap) return feed
  let made = feed.made
  const added: Line[] = page.gap ? [{ id: made++ }] : []
  for (const request of requests) added.push({ id: made++, request })
  return { lines: [...feed.lines, ...added].slice(-kept), made }
}
