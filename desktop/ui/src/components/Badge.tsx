// the tone of each state this page knows. one it does not is shown by the name
// the hub gave it, in no tone.
const tones: Record<string, string> = {
  ready: 'good',
  healthy: 'good',
  running: 'good',
  connected: 'good',
  ok: 'good',
  loading: 'busy',
  draining: 'busy',
  connecting: 'busy',
  pending: 'busy',
  claimed: 'held',
  held: 'held',
  unresponsive: 'bad',
  unhealthy: 'bad',
  failed: 'bad',
  interrupted: 'bad',
  'share not found': 'bad',
  'not granted': 'bad',
  'hub unreachable': 'bad',
  'key refused': 'bad',
}

export function Badge({ state }: { state: string }) {
  return <span className={`badge ${tones[state] ?? ''}`}>{state}</span>
}
