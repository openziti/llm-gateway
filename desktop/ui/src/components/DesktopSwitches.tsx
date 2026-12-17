import { useState } from 'react'
import { ApiError, setDesktopSwitch } from '../api'
import type { DesktopSettings } from '../types'
import { Notice } from './Notice'

type DesktopSwitch = Parameters<typeof setDesktopSwitch>[0]

export function DesktopSwitches({ settings, onSaved }: { settings: DesktopSettings; onSaved: () => void }) {
  const [pending, setPending] = useState<{ setting: DesktopSwitch; enabled: boolean }>()
  const [error, setError] = useState('')

  const change = async (setting: DesktopSwitch, enabled: boolean) => {
    setPending({ setting, enabled })
    setError('')
    try {
      await setDesktopSwitch(setting, enabled)
    } catch (failure) {
      setError(failure instanceof ApiError ? failure.message : String(failure))
    } finally {
      onSaved()
      setPending(undefined)
    }
  }

  if (!settings.desktop_supported) return null

  const toggle = (setting: DesktopSwitch, label: string, disabled = false) => (
    <label>
      <input
        type="checkbox"
        role="switch"
        checked={pending?.setting === setting ? pending.enabled : settings[setting]}
        disabled={disabled || pending !== undefined}
        aria-describedby={disabled ? 'desktop-login-hint' : undefined}
        onChange={(event) => void change(setting, event.target.checked)}
      />
      {label}
    </label>
  )

  return (
    <div className="desktop-switches" aria-label="Desktop settings" role="group">
      {toggle('desktop_integrated', 'Add to my desktop')}
      {toggle('start_at_login', 'Start at login', !settings.configured)}
      {!settings.configured && <p className="hint" id="desktop-login-hint">Set up the client to turn on start at login.</p>}
      {error && <Notice>{error}</Notice>}
    </div>
  )
}
