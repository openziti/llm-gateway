import { useState } from 'react'
import { ApiError } from './api'

// Failure is a control that was not done, with the reason as it was given.
export interface Failure {
  asked: string
  status: number
  message: string
}

// Controls carries a root key's verbs. each target, an engine or a GPU, has one
// under way at most, and shows how its last one was refused.
export interface Controls {
  busy: Record<string, string>
  failed: Record<string, Failure>
  run: (target: string, asked: string, verb: () => Promise<unknown>) => void
  dismiss: (target: string) => void
}

function without<T>(record: Record<string, T>, key: string): Record<string, T> {
  return Object.fromEntries(Object.entries(record).filter(([name]) => name !== key))
}

// useControls calls done after every verb, so the page reads the lab again.
export function useControls(done: () => void): Controls {
  const [busy, setBusy] = useState<Record<string, string>>({})
  const [failed, setFailed] = useState<Record<string, Failure>>({})
  const dismiss = (target: string) => setFailed((before) => without(before, target))
  const run = async (target: string, asked: string, verb: () => Promise<unknown>) => {
    dismiss(target)
    setBusy((before) => ({ ...before, [target]: asked }))
    try {
      await verb()
    } catch (error) {
      const failure = error instanceof ApiError ? error : new ApiError(0, String(error))
      setFailed((before) => ({ ...before, [target]: { asked, status: failure.status, message: failure.message } }))
    }
    setBusy((before) => without(before, target))
    done()
  }
  return { busy, failed, run: (target, asked, verb) => void run(target, asked, verb), dismiss }
}
