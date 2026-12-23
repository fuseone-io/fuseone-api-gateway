// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect } from "react"
import { useTranslations } from "next-intl"
import { TriangleAlert } from "lucide-react"
import { dataPlanesClosedTo } from "@/lib/data-planes"
import { useDataPlaneStore } from "@/stores/data-plane-store"

/** Warns when the data planes in service will not open a stream route's
 * port: it is outside their --stream-ports and --stream-udp-ports. */
export function StreamPortWarning({ port }: { port: string }) {
  const t = useTranslations("streamRoutes")
  const dataPlanes = useDataPlaneStore((s) => s.dataPlanes)
  const fetchDataPlanes = useDataPlaneStore((s) => s.fetchDataPlanes)

  useEffect(() => {
    // Without monitoring:read there is nothing to compare with: no warning.
    fetchDataPlanes().catch(() => {})
  }, [fetchDataPlanes])

  const n = Number(port)
  if (!port.trim() || !Number.isInteger(n) || n < 1 || n > 65535) return null
  const closed = dataPlanesClosedTo(dataPlanes, n)
  if (closed.length === 0) return null
  return (
    <p className="flex items-start gap-1.5 text-xs text-amber-600 dark:text-amber-400">
      <TriangleAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" />
      {t("portClosedOn", { port: n, names: closed.join(", ") })}
    </p>
  )
}
