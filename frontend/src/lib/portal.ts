// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { APISIXConsumer, APISIXConsumerGroup } from "@/types/apisix"

// The label the backend sets on the consumer of a developer portal
// subscription. Such a consumer is kept by its subscription: the console
// shows it, and changes it only through the subscription.
export const PORTAL_SUBSCRIPTION_LABEL = "_fuseone_subscription"

export interface PlanChoice {
  id: string
  label: string
  offered: boolean
  // position in the order offered, from 1; 0 when not offered
  position: number
  // offered, but not a group of this environment
  missing: boolean
}

// planChoices are the plans an API can offer: the environment's groups, then
// the plans it offers that the environment does not have, so that saving
// never drops them unseen.
export function planChoices(groups: APISIXConsumerGroup[], offered: string[]): PlanChoice[] {
  const choice = (id: string, label: string, missing: boolean): PlanChoice => {
    const at = offered.indexOf(id)
    return { id, label, offered: at >= 0, position: at + 1, missing }
  }
  const here = groups.filter((g): g is APISIXConsumerGroup & { id: string } => !!g.id)
  const known = new Set(here.map((g) => g.id))
  return [
    ...here.map((g) => choice(g.id, g.desc || g.id, false)),
    ...offered.filter((id) => !known.has(id)).map((id) => choice(id, id, true)),
  ]
}

// planLabel names a plan by its group's description, else by its id.
export function planLabel(id: string, groups: APISIXConsumerGroup[]): string {
  return groups.find((g) => g.id === id)?.desc || id
}

// portalSubscriptionOf is the portal subscription consumer belongs to, or
// null for a consumer the console manages.
export function portalSubscriptionOf(consumer: Partial<APISIXConsumer> | null | undefined): string | null {
  return consumer?.labels?.[PORTAL_SUBSCRIPTION_LABEL] || null
}
