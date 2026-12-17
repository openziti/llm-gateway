import { useCallback, useEffect, useRef, useState } from 'react'
import { ApiError, get } from './api'
import { emptyFeed, extend, type Feed } from './feed.ts'
import type { RequestPage } from './types'

const interval = 2000

// usePoll runs a task at once and then every two seconds while it is active,
// never twice at a time. a change of wake runs it again at once.
function usePoll(active: boolean, wake: number, task: (signal: AbortSignal) => Promise<void>) {
  useEffect(() => {
    if (!active) return
    const control = new AbortController()
    let timer: number | undefined
    const turn = async () => {
      await task(control.signal)
      if (!control.signal.aborted) timer = window.setTimeout(turn, interval)
    }
    void turn()
    return () => {
      control.abort()
      window.clearTimeout(timer)
    }
  }, [active, wake, task])
}

// Read is the last good answer, and what went wrong since, if anything did.
export interface Read<T> {
  data?: T
  error?: ApiError
}

const asApiError = (error: unknown) => (error instanceof ApiError ? error : new ApiError(0, String(error)))

export function useRead<T>(path: string, active: boolean, wake: number): Read<T> {
  const [read, setRead] = useState<Read<T>>({})
  const task = useCallback(
    async (signal: AbortSignal) => {
      try {
        const data = await get<T>(path, signal)
        if (!signal.aborted) setRead({ data })
      } catch (error) {
        if (!signal.aborted) setRead((before) => ({ data: before.data, error: asApiError(error) }))
      }
    },
    [path],
  )
  usePoll(active, wake, task)
  return read
}

// useFeed reads the request feed from where it last stopped. the position is
// kept while the hub is away, so that the hub can say what was missed.
export function useFeed(active: boolean, wake: number): Read<Feed> {
  const position = useRef('')
  const [read, setRead] = useState<Read<Feed>>({})
  const task = useCallback(async (signal: AbortSignal) => {
    try {
      const after = position.current === '' ? '' : `&after=${encodeURIComponent(position.current)}`
      const page = await get<RequestPage>(`/api/hub/requests?limit=200${after}`, signal)
      if (signal.aborted) return
      position.current = page.next
      setRead((before) => ({ data: extend(before.data ?? emptyFeed, page) }))
    } catch (error) {
      if (!signal.aborted) setRead((before) => ({ data: before.data, error: asApiError(error) }))
    }
  }, [])
  usePoll(active, wake, task)
  return read
}
