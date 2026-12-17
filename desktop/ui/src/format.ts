// duration writes seconds short: 840ms, 4.2s, 3m 5s, 2h 10m, 4d 3h.
export function duration(seconds: number): string {
  if (seconds < 0.9995) return `${Math.round(Math.max(0, seconds) * 1000)}ms`
  if (seconds < 59.95) return `${seconds.toFixed(1)}s`
  return age(seconds)
}

// age writes whole seconds and up, for something that is still going on.
export function age(seconds: number): string {
  const whole = Math.max(0, Math.round(seconds))
  const pairs: [number, string, number, string][] = [
    [86400, 'd', 3600, 'h'],
    [3600, 'h', 60, 'm'],
    [60, 'm', 1, 's'],
  ]
  for (const [large, largeUnit, small, smallUnit] of pairs) {
    if (whole >= large) {
      const rest = Math.floor((whole % large) / small)
      return `${Math.floor(whole / large)}${largeUnit}${rest > 0 ? ` ${rest}${smallUnit}` : ''}`
    }
  }
  return `${whole}s`
}

export const gib = (mib: number) => (mib / 1024).toFixed(1)

export const count = (n: number) => n.toLocaleString('en-US')

export const clock = (at: string) => new Date(at).toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false })
