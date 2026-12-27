// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { PromotionRequest } from "@/types/promotion"

/** Whether a promotion can be rolled back, and if not, the message key saying why. */
export type RollbackAvailability = { available: true } | { available: false; reason: string }

/**
 * What the console knows about rolling promo back; null for a promotion
 * that is not deployed. The server still refuses once the target holds
 * another deployment than the promotion's.
 */
export function rollbackAvailability(promo: PromotionRequest): RollbackAvailability | null {
  if (promo.status !== "deployed") return null
  switch (promo.target_previous) {
    case "snapshot":
      return { available: true }
    case "none":
      return { available: false, reason: "rollbackFirstDeployment" }
    default:
      return { available: false, reason: "rollbackNotRecorded" }
  }
}
