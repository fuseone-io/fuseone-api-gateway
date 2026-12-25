// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { UpstreamHealthNode, UpstreamHealthStatus } from "@/types/apisix"

export type HealthTone = "healthy" | "degraded" | "unhealthy"

/** How a node's health reads: mostly healthy or mostly unhealthy nodes
 * (on their way to a change, or seen differently by the data planes)
 * are partly healthy. */
export function healthTone(status: UpstreamHealthStatus): HealthTone {
  if (status === "healthy") return "healthy"
  if (status === "unhealthy") return "unhealthy"
  return "degraded"
}

/** On the FuseOne Gateway, how many of the data planes that check the
 * node find it healthy, and what each one finds; null for a single data
 * plane (nothing to combine). */
export function dataPlaneSummary(node: UpstreamHealthNode): { healthy: number; total: number; detail: string } | null {
  const planes = node.data_planes ?? []
  if (planes.length < 2) return null
  return {
    healthy: planes.filter((p) => p.status === "healthy").length,
    total: planes.length,
    detail: planes.map((p) => `${p.name}: ${p.status}`).join(" · "),
  }
}
