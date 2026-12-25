// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useLocale, useTranslations } from "next-intl"
import { TriangleAlert } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import type { DataPlaneState, DataPlaneStatus, DataPlaneTraffic } from "@/lib/data-planes"
import type { DataPlane } from "@/types/data-plane"

const STATE_STYLE: Record<DataPlaneState, string> = {
  online: "bg-emerald-600/15 text-emerald-700 dark:text-emerald-400 hover:bg-emerald-600/15",
  offline: "bg-amber-500/15 text-amber-700 dark:text-amber-400 hover:bg-amber-500/15",
  never: "bg-muted text-muted-foreground hover:bg-muted",
  revoked: "bg-destructive/15 text-destructive hover:bg-destructive/15",
  expired: "bg-destructive/15 text-destructive hover:bg-destructive/15",
}

const TRAFFIC_STYLE: Record<DataPlaneTraffic, string> = {
  serving: "bg-emerald-600/15 text-emerald-700 dark:text-emerald-400 hover:bg-emerald-600/15",
  none: "bg-destructive/15 text-destructive hover:bg-destructive/15",
  stale: "bg-amber-500/15 text-amber-700 dark:text-amber-400 hover:bg-amber-500/15",
  unknown: "bg-muted text-muted-foreground hover:bg-muted",
}

/** "3 minutes ago", "in 20 days", or `never` when there is no time. */
export function relativeTime(iso: string | null, locale: string, never: string): string {
  if (!iso) return never
  const secs = Math.round((new Date(iso).getTime() - Date.now()) / 1000)
  const rtf = new Intl.RelativeTimeFormat(locale, { numeric: "auto" })
  const abs = Math.abs(secs)
  if (abs < 60) return rtf.format(secs, "second")
  if (abs < 3600) return rtf.format(Math.round(secs / 60), "minute")
  if (abs < 86400) return rtf.format(Math.round(secs / 3600), "hour")
  return rtf.format(Math.round(secs / 86400), "day")
}

/** The data plane's link to the control plane. */
export function DataPlaneStateBadge({ state }: { state: DataPlaneState }) {
  const t = useTranslations("dataPlanes")
  return <Badge className={STATE_STYLE[state]}>{t(`state.${state}`)}</Badge>
}

/** Whether it can serve traffic: a configuration served, none, or not reported. */
export function DataPlaneTrafficBadge({ traffic }: { traffic: DataPlaneTraffic }) {
  const t = useTranslations("dataPlanes")
  return <Badge className={TRAFFIC_STYLE[traffic]}>{t(`traffic.${traffic}`)}</Badge>
}

/** The revision it serves against the environment's, what of it could not
 * be built, and a revision it refused. */
export function DataPlaneRevision({ dp, status, revision }: { dp: DataPlane; status: DataPlaneStatus; revision: number }) {
  const t = useTranslations("dataPlanes")
  const locale = useLocale()
  if (status.applied === null) {
    return (
      <span className="text-muted-foreground" title={t("notReportedHint")}>
        {dp.last_seen_at ? t("sentOnly", { n: dp.last_revision }) : "–"}
      </span>
    )
  }
  const behind = status.sync === "behind" && status.state !== "revoked"
  return (
    <div className="space-y-0.5">
      <span className={behind ? "text-amber-600 dark:text-amber-400" : undefined}>
        {status.applied}
        {behind && ` · ${t("behind", { n: revision - status.applied })}`}
      </span>
      {dp.applied_at && (
        <div className="text-xs text-muted-foreground">
          {t("confirmed", { when: relativeTime(dp.applied_at, locale, "") })}
        </div>
      )}
      {status.errors.length > 0 && (
        <div
          className="flex items-center gap-1 text-xs text-amber-600 dark:text-amber-400"
          title={status.errors.join("\n")}
        >
          <TriangleAlert className="h-3 w-3 shrink-0" />
          <span className="truncate max-w-[260px]">
            {t("servedWithErrors", { n: status.errors.length, first: status.errors[0] })}
          </span>
        </div>
      )}
      {status.refused && (
        <div
          className="flex items-center gap-1 text-xs text-destructive"
          title={status.refused.error}
        >
          <TriangleAlert className="h-3 w-3 shrink-0" />
          <span className="truncate max-w-[260px]">
            {t("refused", { n: status.refused.revision, why: status.refused.error })}
          </span>
        </div>
      )}
    </div>
  )
}
