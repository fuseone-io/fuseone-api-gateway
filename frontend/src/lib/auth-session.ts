// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// The console's sign-in session, as the tab sees it. A session ends when
// it is replaced by a sign-in (here or in another tab), signed out or
// expired; renewing its token keeps it. What belongs to the session (the
// plan keys just issued) listens here and is forgotten when it ends.
//
// Each sign-in writes a new session_id next to the tokens: another tab
// sees it change through the storage event, and tells a new session from
// a renewed token, which changes access_token alone.
//
// A listener learns what follows: "replaced", another session is there
// (read what it needs again, as that identity); "ended", none is.

const SESSION_KEY = "session_id"
export type SessionNext = "replaced" | "ended"
const listeners = new Set<(next: SessionNext) => void>()

/** Calls listener each time the session ends; returns the unsubscribe. */
export function onSessionEnd(listener: (next: SessionNext) => void): () => void {
  listeners.add(listener)
  return () => { listeners.delete(listener) }
}

/** The session of this tab ended: tell every listener. */
export function endSession(next: SessionNext = "ended") {
  for (const l of listeners) l(next)
}

/** The current session's mark, null without one (or outside a browser). */
export function currentSessionId(): string | null {
  if (typeof localStorage === "undefined") return null
  return localStorage.getItem(SESSION_KEY)
}

function newSessionId(): string {
  if (typeof crypto !== "undefined" && "randomUUID" in crypto) return crypto.randomUUID()
  return `${Date.now()}-${Math.random().toString(36).slice(2)}`
}

/** A sign-in started a new session: the one before it ends, here and in the other tabs. */
export function startSession() {
  endSession("replaced")
  if (typeof localStorage !== "undefined") localStorage.setItem(SESSION_KEY, newSessionId())
}

/** The session was signed out or expired in this tab. */
export function clearSession() {
  endSession("ended")
  if (typeof localStorage !== "undefined") localStorage.removeItem(SESSION_KEY)
}

if (typeof window !== "undefined") {
  window.addEventListener("storage", (e) => {
    // key null: the other tab cleared the whole storage.
    if (e.key === null) return endSession("ended")
    if (e.key === SESSION_KEY && e.newValue !== e.oldValue) return endSession(e.newValue ? "replaced" : "ended")
    if (e.key === "access_token" && e.newValue === null) return endSession("ended")
  })
}
