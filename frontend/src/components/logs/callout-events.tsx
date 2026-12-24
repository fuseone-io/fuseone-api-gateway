// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useTranslations } from "next-intl"
import { Badge } from "@/components/ui/badge"
import { formatLatency } from "@/lib/logs"
import type { CalloutEvent, CalloutOutcome } from "@/types/logs"

const TONE: Record<CalloutOutcome, string> = {
  ok: "bg-emerald-600/15 text-emerald-700 dark:text-emerald-400 hover:bg-emerald-600/15",
  dispatched: "bg-sky-500/15 text-sky-700 dark:text-sky-400 hover:bg-sky-500/15",
  rejected: "bg-amber-500/15 text-amber-700 dark:text-amber-400 hover:bg-amber-500/15",
  failed: "bg-destructive/15 text-destructive hover:bg-destructive/15",
  failed_ignored: "bg-destructive/15 text-destructive hover:bg-destructive/15",
}

/** What a request's http-callout calls did, in the order they ran. */
export function CalloutEvents({ events }: { events: CalloutEvent[] }) {
  const t = useTranslations("logs")
  return (
    <ul className="space-y-2">
      {events.map((e, i) => (
        <li key={i} className="space-y-1 rounded-lg border p-2.5 text-sm">
          <div className="flex flex-wrap items-center gap-2">
            <Badge className={TONE[e.event] ?? ""}>{t(`callouts.outcome.${e.event}`)}</Badge>
            {e.status !== undefined && (
              <span className="font-mono text-xs">
                {t("callouts.status")} {e.status}
              </span>
            )}
            {e.rejected_with !== undefined && (
              <span className="font-mono text-xs">
                {t("callouts.rejectedWith")} {e.rejected_with}
              </span>
            )}
            {e.cached && <Badge variant="outline">{t("callouts.cached")}</Badge>}
            {e.timeout && <Badge variant="outline">{t("callouts.timeout")}</Badge>}
            <span className="ml-auto font-mono text-xs tabular-nums text-muted-foreground">
              {formatLatency(e.duration_ms)}
            </span>
          </div>
          <div className="break-all font-mono text-xs text-muted-foreground">{e.url}</div>
          {e.swallowed_by && (
            <div className="text-xs">
              {t("callouts.swallowedBy")} <code className="font-mono">{e.swallowed_by}</code>
            </div>
          )}
          {e.error && <div className="break-all font-mono text-xs text-destructive">{e.error}</div>}
          {e.body && (
            <pre className="whitespace-pre-wrap break-all rounded bg-muted p-2 font-mono text-xs">{e.body}</pre>
          )}
        </li>
      ))}
    </ul>
  )
}
