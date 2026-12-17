import type { ReactNode } from 'react'
import type { Failure } from '../controls'

export function Notice({ children, onDismiss }: { children: ReactNode; onDismiss?: () => void }) {
  return (
    <div className="notice" role="status">
      <div>{children}</div>
      {onDismiss && (
        <button type="button" className="quiet" onClick={onDismiss}>
          Dismiss
        </button>
      )}
    </div>
  )
}

// Refused shows why a control was not done. the reason is the hub's or the
// harness's, as it gave it.
export function Refused({ failure, onDismiss }: { failure?: Failure; onDismiss: () => void }) {
  if (!failure) return null
  const refused = failure.status >= 400 && failure.status < 500
  return (
    <Notice onDismiss={onDismiss}>
      <strong>{refused ? 'Refused' : 'Failed'}</strong> to {failure.asked}
      {failure.status > 0 && <span className="data"> ({failure.status})</span>}: <span className="said">{failure.message}</span>
    </Notice>
  )
}
