// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

export interface Subscription {
  id: string
  consumer_username: string
  api_definition_id: string
  plan_id: string
  // console: made by an operator for an application; portal: requested by a
  // developer on the developer portal, with its own application and key
  origin: "console" | "portal"
  status: "pending" | "active" | "suspended" | "revoked"
  requested_by?: string
  approved_by?: string
  requested_at: string
  approved_at?: string
  revoked_at?: string
  notes: string
  created_at: string
  updated_at: string
}

export interface CreateSubscriptionRequest {
  consumer_username: string
  api_definition_id: string
  plan_id?: string
  notes?: string
}

export interface ReviewSubscriptionRequest {
  action: "approve" | "reject"
  notes?: string
}

// SubscriptionTransition is a transition's answer: the subscription, in how
// many environments its plan could not be given or taken away, and in how
// many it was not given because the consumer has a group set by hand there.
export interface SubscriptionTransition {
  subscription: Subscription
  planSyncFailed: number
  planLeftManual: number
}
