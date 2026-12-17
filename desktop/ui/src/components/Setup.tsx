import { useState, type FormEvent } from 'react'
import { ApiError, setUp } from '../api'
import type { ClientState } from '../types'
import { Notice } from './Notice'

const empty = { zrok_share_token: '', key: '', zrok_account_token: '', zrok_service: '' }

// Setup asks for what the hub's owner hands out, and for the zrok account's
// token where the machine is not enabled yet. onClose is given when it was
// opened by hand, over settings that are already saved.
export function Setup({ client, onSaved, onClose }: { client: ClientState; onSaved: () => void; onClose?: () => void }) {
  const [fields, setFields] = useState(empty)
  const [ownService, setOwnService] = useState(false)
  const [busy, setBusy] = useState(false)
  const [saved, setSaved] = useState(false)
  const [error, setError] = useState('')
  // what is saved is kept unless typed over.
  const keeps = client.state !== 'not set up'
  const kept = keeps ? 'saved already; leave empty to keep it' : undefined

  const submit = async (event: FormEvent) => {
    event.preventDefault()
    setBusy(true)
    setError('')
    setSaved(false)
    try {
      await setUp(ownService ? fields : { ...fields, zrok_service: '' })
      setFields(empty)
      setSaved(true)
      onSaved()
    } catch (failure) {
      setError(failure instanceof ApiError ? failure.message : String(failure))
    }
    setBusy(false)
  }

  const field = (name: keyof typeof empty, type: string, required: boolean, placeholder?: string) => (
    <input
      id={name}
      type={type}
      autoComplete="off"
      spellCheck={false}
      required={required}
      placeholder={placeholder}
      value={fields[name]}
      onChange={(event) => setFields({ ...fields, [name]: event.target.value })}
    />
  )

  return (
    <section className="card setup" aria-labelledby="setup-title">
      <h2 id="setup-title">{onClose ? 'Change the share token or key' : 'Set up'}</h2>
      <p>The hub’s owner gives you a share token and a key.{!client.zrok_enabled && ' You bring a zrok account.'}</p>
      <form onSubmit={(event) => void submit(event)}>
        <label htmlFor="zrok_share_token">Share token</label>
        {field('zrok_share_token', 'text', !keeps, kept)}
        <label htmlFor="key">Key</label>
        {field('key', 'password', !keeps, kept)}
        {!client.zrok_enabled && (
          <>
            <label htmlFor="zrok_account_token">zrok account token</label>
            <div>
              {field('zrok_account_token', 'password', true)}
              <p className="hint">
                This machine is not enabled with zrok yet. The client enables it once, and zrok keeps the token, not this client.
              </p>
            </div>
          </>
        )}
        {ownService ? (
          <>
            <label htmlFor="zrok_service">zrok service address</label>
            {field('zrok_service', 'url', false, 'https://')}
          </>
        ) : (
          <button type="button" className="link" onClick={() => setOwnService(true)}>
            Do you run your own zrok?
          </button>
        )}
        <div className="actions">
          <button type="submit" className="primary" disabled={busy}>
            {busy ? 'Saving…' : client.zrok_enabled ? 'Save and connect' : 'Enable and connect'}
          </button>
          {onClose && (
            <button type="button" onClick={onClose}>
              Close
            </button>
          )}
        </div>
      </form>
      {error && <Notice>{error}</Notice>}
      {saved && <p role="status">{onClose ? 'Saved.' : 'Saved. Connecting…'}</p>}
    </section>
  )
}
