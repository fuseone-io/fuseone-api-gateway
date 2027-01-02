// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

/** A promotion of an API (api_definition_id) or of an Event API (event_api_id). */
export interface PromotionRequest {
  id: string
  api_definition_id?: string
  event_api_id?: string
  source_env_id: string
  target_env_id: string
  status: "pending" | "approved" | "rejected" | "deployed" | "failed" | "rolled_back"
  definition_snapshot: unknown
  diff_summary?: DiffResult
  requested_by: string
  reviewed_by?: string
  review_comment: string
  requested_at: string
  reviewed_at?: string
  deployed_at?: string
  /**
   * What the target held before the promotion was deployed: a deployment
   * of the API ("snapshot"), which a rollback redeploys, none ("none"), or
   * not known (null: deployed before this was kept).
   */
  target_previous?: "snapshot" | "none" | null
  rolled_back_by?: string
  rolled_back_at?: string
}

export type CreatePromotionRequest = (
  | { api_definition_id: string; event_api_id?: never }
  | { event_api_id: string; api_definition_id?: never }
) & {
  source_env_id: string
  target_env_id: string
}

export interface ReviewPromotionRequest {
  action: "approve" | "reject"
  comment?: string
}

export interface DiffResult {
  added?: DiffEntry[]
  removed?: DiffEntry[]
  changed?: DiffEntry[]
  /** What a promotion changes of the target's plans; absent in promotions that recorded none. */
  plans?: PlanDiff
  /** The target had no deployment of the API when the promotion was asked: everything is added. */
  target_absent?: boolean
  /**
   * Why the promotion cannot run as the target was when it was asked: its
   * plans are then a preview. adhere_target: the API did not adhere to
   * plans there; legacy_target: it did, and this would take it back to
   * legacy; unrecorded: the source records no plans, and the target adhered.
   */
  plans_refusal?: PlansRefusal | string
}

/** unknown: a deployment recorded before modes were; none: no deployment (a target without the API). */
export type DeploymentAuthMode = "plans" | "legacy" | "unknown" | "none" | string

export type PlansRefusal = "adhere_target" | "legacy_target" | "unrecorded"

export interface PlanDiff {
  mode: { from: DeploymentAuthMode; to: DeploymentAuthMode }
  /** Present only when the technical settings change. */
  settings?: { from: Record<string, unknown> | null; to: Record<string, unknown> | null }
  /** Plans whose served revision changes; null where a side does not serve it. */
  revisions: { plan_id: string; from: number | null; to: number | null }[]
}

export interface DiffEntry {
  path: string
  old_value?: unknown
  new_value?: unknown
}
