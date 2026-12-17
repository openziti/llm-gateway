const release = /^v(\d+)\.(\d+)\.(\d+)$/

// isNewer says whether one release is newer than another. a developer build has
// no version, and is compared with nothing.
export function isNewer(hub: string, client: string): boolean {
  const a = release.exec(hub)
  const b = release.exec(client)
  if (!a || !b) return false
  for (const part of [1, 2, 3]) {
    const difference = Number(a[part]) - Number(b[part])
    if (difference !== 0) return difference > 0
  }
  return false
}
