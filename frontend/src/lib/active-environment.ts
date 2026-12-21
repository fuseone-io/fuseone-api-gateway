// The environment this tab works on. Each tab keeps its own: the cookie only
// remembers the last choice for the next visit, so switching in one tab
// never sends another tab's edits to the wrong environment.

const COOKIE = "active_environment_id"
const COOKIE_MAX_AGE = 60 * 60 * 24 * 365 // 1 year

function readCookie(): string | null {
  if (typeof document === "undefined") return null
  const match = document.cookie.match(/(?:^|;\s*)active_environment_id=([^;]*)/)
  return match ? decodeURIComponent(match[1]) : null
}

function writeCookie(id: string | null) {
  if (typeof document === "undefined") return
  document.cookie = id
    ? `${COOKIE}=${encodeURIComponent(id)}; path=/; max-age=${COOKIE_MAX_AGE}`
    : `${COOKIE}=; path=/; max-age=0`
}

let current: string | null = readCookie()
const listeners = new Set<(id: string | null) => void>()

export function activeEnvironmentId(): string | null {
  return current
}

/** Switches this tab's environment; listeners drop what they kept of the previous one. */
export function setActiveEnvironmentId(id: string | null) {
  writeCookie(id)
  if (id === current) return
  current = id
  for (const listener of listeners) listener(id)
}

/** Calls `listener` when this tab switches environment; returns the unsubscribe. */
export function onEnvironmentChange(listener: (id: string | null) => void): () => void {
  listeners.add(listener)
  return () => listeners.delete(listener)
}
