import { useEffect, useRef, useState } from 'react'
import { previewClaim } from '../engines'
import { age } from '../format'
import type { Gpu, Host, Snapshot } from '../types'

// ClaimDialog says what a claim will do before it is sent. the preview follows
// the snapshot while the dialog is open.
export function ClaimDialog({
  snapshot,
  host,
  gpu,
  onClaim,
  onClose,
}: {
  snapshot: Snapshot
  host: Host
  gpu: Gpu
  onClaim: (note: string, grace: 'host' | 'none') => void
  onClose: () => void
}) {
  const dialog = useRef<HTMLDialogElement>(null)
  const [note, setNote] = useState('')
  const [grace, setGrace] = useState<'host' | 'none'>('host')
  useEffect(() => {
    const element = dialog.current
    element?.showModal()
    return () => element?.close()
  }, [])
  const { stops, strands } = previewClaim(snapshot, host, gpu.index)
  const wait = host.grace_s === undefined ? 'the host’s grace period' : `up to ${age(host.grace_s)}`
  return (
    <dialog
      ref={dialog}
      aria-labelledby="claim-title"
      onCancel={(event) => {
        event.preventDefault()
        onClose()
      }}
    >
      <form
        onSubmit={(event) => {
          event.preventDefault()
          onClaim(note.trim(), grace)
        }}
      >
        <h2 id="claim-title">
          Claim gpu {gpu.index} on {host.name}
        </h2>
        <p>{stops.length === 0 ? 'No engine is running on it.' : `This stops ${stops.join(', ')}.`}</p>
        {strands.length > 0 && (
          <p className="warning" role="alert">
            <strong>Nothing will be left serving {strands.join(', ')}.</strong> Requests for {strands.length === 1 ? 'it' : 'them'} will be refused until
            an engine is back.
          </p>
        )}
        <label htmlFor="claim-note">Note, if you like</label>
        <input id="claim-note" value={note} onChange={(event) => setNote(event.target.value)} autoComplete="off" />
        <fieldset>
          <legend>Requests in progress</legend>
          <label>
            <input type="radio" name="grace" checked={grace === 'host'} onChange={() => setGrace('host')} /> Let them finish, waiting {wait}
          </label>
          <label>
            <input type="radio" name="grace" checked={grace === 'none'} onChange={() => setGrace('none')} /> Cut them off and take the GPU now
          </label>
        </fieldset>
        <div className="actions">
          <button type="submit" className="primary">
            Claim
          </button>
          <button type="button" onClick={onClose}>
            Cancel
          </button>
        </div>
      </form>
    </dialog>
  )
}
