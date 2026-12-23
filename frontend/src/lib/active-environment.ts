// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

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

/** What a request started before a switch rejects with: its answer belongs to the environment left. */
export class EnvironmentChangedError extends Error {
  constructor() {
    super("The environment changed before the answer arrived")
    this.name = "EnvironmentChangedError"
  }
}

export function isEnvironmentChange(err: unknown): err is EnvironmentChangedError {
  return err instanceof EnvironmentChangedError
}

let current: string | null = readCookie()
// Counts switches, so A → B → A does not make a read started in the first A current again
let generation = 0
let switching = new AbortController()
const listeners = new Set<(id: string | null) => void>()

export function activeEnvironmentId(): string | null {
  return current
}

/** Changes at every switch: an operation compares the one it started in with the one now. */
export function environmentGeneration(): number {
  return generation
}

/** Aborts at the next switch. */
export function environmentSignal(): AbortSignal {
  return switching.signal
}

/** Switches this tab's environment; listeners drop what they kept of the previous one. */
export function setActiveEnvironmentId(id: string | null) {
  writeCookie(id)
  if (id === current) return
  current = id
  generation++
  const left = switching
  switching = new AbortController()
  left.abort(new EnvironmentChangedError())
  for (const listener of listeners) listener(id)
}

/** Calls `listener` when this tab switches environment; returns the unsubscribe. */
export function onEnvironmentChange(listener: (id: string | null) => void): () => void {
  listeners.add(listener)
  return () => listeners.delete(listener)
}

/**
 * Keeps one query's answers in order: each call returns a check that holds
 * while no later call of the same query started and the tab stayed in the
 * same environment.
 */
export function latestOnly(): () => () => boolean {
  let seq = 0
  onEnvironmentChange(() => seq++)
  return () => {
    const mine = ++seq
    return () => mine === seq
  }
}
