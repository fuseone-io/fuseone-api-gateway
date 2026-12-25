// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { AlertTriangle, CheckCircle2, XCircle } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { healthTone } from "@/lib/upstream-health"
import type { UpstreamHealthStatus } from "@/types/apisix"

/** A node's health: healthy, partly healthy (mostly healthy or mostly
 * unhealthy) or unhealthy, in the caller's words. */
export function UpstreamHealthBadge({ status, labels }: {
  status: UpstreamHealthStatus
  labels: { healthy: string; degraded: string; unhealthy: string }
}) {
  const tone = healthTone(status)
  if (tone === "healthy") {
    return (
      <Badge variant="default" className="bg-emerald-600 hover:bg-emerald-700 gap-1">
        <CheckCircle2 className="h-3 w-3" />
        {labels.healthy}
      </Badge>
    )
  }
  if (tone === "degraded") {
    return (
      <Badge variant="outline" className="gap-1 border-amber-500 text-amber-600" title={status}>
        <AlertTriangle className="h-3 w-3" />
        {labels.degraded}
      </Badge>
    )
  }
  return (
    <Badge variant="destructive" className="gap-1">
      <XCircle className="h-3 w-3" />
      {labels.unhealthy}
    </Badge>
  )
}
