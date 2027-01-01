// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { api } from "@/lib/api-client"
import { activeEnvironmentId } from "@/lib/active-environment"
import { usePlansStore } from "@/stores/plans-store"

// A plan key just issued, shown once. It lives here, in the tab's memory,
// and nowhere else: not in a store, the URL or any persistence. It
// outlives an environment switch, which remounts the page that asked for
// it, and is forgotten when its dialog closes or the session ends.
//
// The dialog that shows it may be rendered in several places (the
// dashboard's environment scope, and the subscriptions table): the host
// marked primary shows it when mounted, else the first fallback.

export interface IssuedPlanKey {
  token: string
  subscriptionId: string
  environmentId: string | null
}

let issued: IssuedPlanKey | null = null
const listeners = new Set<() => void>()
const notify = () => { for (const l of listeners) l() }

export function subscribeIssuedPlanKey(listener: () => void): () => void {
  listeners.add(listener)
  return () => { listeners.delete(listener) }
}

export function issuedPlanKey(): IssuedPlanKey | null {
  return issued
}

/** Forgets the key shown: its dialog closed, or the session ended. */
export function discardIssuedPlanKeys() {
  if (issued === null) return
  issued = null
  notify()
}

/**
 * Issues (or rotates) a subscription's key. The answer is kept even if the
 * tab switched environment meanwhile: the server already made the key, and
 * this is the only time it can be read.
 */
export async function issuePlanKey(subscriptionId: string, version: number, rotate: boolean): Promise<void> {
  const environmentId = activeEnvironmentId()
  const answer = await api.issuePlanKey(subscriptionId, version, { rotate })
  issued = { token: answer.token, subscriptionId, environmentId }
  notify()
  await usePlansStore.getState().subscriptionChanged(subscriptionId, environmentId)
}

// Which mounted dialog shows the key.
const primaries = new Set<symbol>()
const fallbacks: symbol[] = []

export function registerIssuedPlanKeyHost(me: symbol, primary: boolean): () => void {
  if (primary) primaries.add(me)
  else fallbacks.push(me)
  notify()
  return () => {
    primaries.delete(me)
    const i = fallbacks.indexOf(me)
    if (i >= 0) fallbacks.splice(i, 1)
    notify()
  }
}

export function showsIssuedPlanKey(me: symbol): boolean {
  if (primaries.size > 0) return primaries.values().next().value === me
  return fallbacks[0] === me
}
