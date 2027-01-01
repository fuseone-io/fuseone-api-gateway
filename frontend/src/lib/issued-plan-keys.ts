// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { api } from "@/lib/api-client"
import { activeEnvironmentId } from "@/lib/active-environment"
import { usePlansStore } from "@/stores/plans-store"

// Plan keys just issued, each shown once. They live here, in the tab's
// memory, and nowhere else: not in a store, the URL or any persistence.
// They outlive an environment switch, which remounts the page that asked
// for them. Replies are shown one at a time, in the order they arrived:
// the next one only once the current one is acknowledged. The end of the
// session forgets them all, and drops any reply still on its way.
//
// The dialog that shows them may be rendered in several places (the
// dashboard's environment scope, and the subscriptions table): the host
// marked primary shows them when mounted, else the first fallback.

export interface IssuedPlanKey {
  token: string
  subscriptionId: string
  environmentId: string | null
}

let queue: IssuedPlanKey[] = []
// Advances at each end of session: a reply to an issuance started before it is dropped.
let session = 0
const listeners = new Set<() => void>()
const notify = () => { for (const l of listeners) l() }

export function subscribeIssuedPlanKey(listener: () => void): () => void {
  listeners.add(listener)
  return () => { listeners.delete(listener) }
}

/** The key to show now, if any. */
export function issuedPlanKey(): IssuedPlanKey | null {
  return queue[0] ?? null
}

/** The key shown was read: show the next one, if any. */
export function acknowledgeIssuedPlanKey() {
  if (queue.length === 0) return
  queue = queue.slice(1)
  notify()
}

/** The session ended: forget every key, shown or waiting, and any reply still to come. */
export function discardIssuedPlanKeys() {
  session++
  if (queue.length === 0) return
  queue = []
  notify()
}

/**
 * Issues (or rotates) a subscription's key. The answer is kept even if the
 * tab switched environment meanwhile: the server already made the key, and
 * this is the only time it can be read. Not if the session ended meanwhile.
 */
export async function issuePlanKey(subscriptionId: string, version: number, rotate: boolean): Promise<void> {
  const mine = session
  const environmentId = activeEnvironmentId()
  const answer = await api.issuePlanKey(subscriptionId, version, { rotate })
  if (mine !== session) return
  queue = [...queue, { token: answer.token, subscriptionId, environmentId }]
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
