// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

export interface PromotionRequest {
  id: string
  api_definition_id: string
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

export interface CreatePromotionRequest {
  api_definition_id: string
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
}

export interface DiffEntry {
  path: string
  old_value?: unknown
  new_value?: unknown
}
