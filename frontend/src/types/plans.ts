// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// The plans model of /api/v1: an API's plans, the applications that
// subscribe to them, the subscriptions and their keys.

export type PlanSecurity = "keyless" | "api_key"
export type PlanStatus = "staging" | "published" | "deprecated" | "closed"
export type PlanValidation = "auto" | "manual"

export interface Plan {
  id: string
  api_definition_id: string
  slug: string
  security: PlanSecurity
  status: PlanStatus
  validation: PlanValidation
  name: string
  description: string
  characteristics: string[]
  position: number
  /** The latest frozen revision of its rules: what the next deployment serves. */
  latest_revision: number | null
  /** The strong ETag is this version, quoted. */
  version: number
  /** The environments whose deployment serves the plan, and at which revision. */
  deployments?: PlanDeployment[]
}

export interface PlanDeployment {
  environment_id: string
  revision: number
}

export interface PlanApplication {
  id: string
  slug: string
  name: string
  description: string
  status: "active" | "archived"
  owner_id: string | null
  version: number
}

export type PlanSubscriptionStatus = "pending" | "accepted" | "paused" | "rejected" | "closed"
export type SubscriptionAction = "approve" | "reject" | "pause" | "resume" | "close"

export interface PlanSubscription {
  id: string
  api_definition_id: string
  plan_id: string
  application_id: string
  environment_id: string
  status: PlanSubscriptionStatus
  version: number
}

/** A key as listed: never the key itself. */
export interface PlanKey {
  id: string
  subscription_id: string
  hint: string
  created_at: string
  expires_at: string | null
  grace_until: string | null
  replaced_by: string | null
  revoked_at: string | null
}

export interface IssuedPlanKey {
  key: PlanKey
  /** Shown once. */
  token: string
}

export type AdhesionState = "none" | "transition" | "active"

export interface AdhesionWait {
  data_plane: string
  reason:
    | "no_serving_node"
    | "legacy_gateway"
    | "offline_start_allowed"
    | "cache_unsafe"
    | "behind_target"
    | "no_lease"
    | "undeclared_control_plane"
}

// The environment's plans configuration against its budget (32 MiB), as
// last measured. Past it, a write that would make it larger is refused.
export interface PlansSnapshot {
  budget_bytes: number
  stored_bytes: number
  message_bytes: number
  free_bytes: number
  utilization: number
  level: "ok" | "warning" | "full"
  reason: "message" | "stored"
  measured_at: string | null
}

export interface PlansEnvironment {
  adhered_apis: number
  offline_window_accepted: boolean
  offline_window_seconds: number | null
  not_ready: AdhesionWait[]
  // Absent from an earlier server.
  plans_snapshot?: PlansSnapshot
}

// What keeps an API from being protected by its plans, and where.
export interface AdhesionBlocker {
  code: string
  resource: string
}

export interface ApiAdhesion {
  state: AdhesionState
  target_revision: number
  waiting: AdhesionWait[]
  environment: PlansEnvironment
  // Of the configuration committed now; absent from an earlier server.
  blockers?: AdhesionBlocker[]
  activated?: boolean
}

export interface AdhereRequest {
  unlisted_nodes_retired?: boolean
  offline_window_seconds?: number
}
