// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useTranslations } from "next-intl"
import type { DiffResult, DiffEntry, PlanDiff } from "@/types/promotion"
import { Badge } from "@/components/ui/badge"

function formatValue(val: unknown): string {
  if (val === null || val === undefined) return "null"
  if (typeof val === "string") return `"${val}"`
  if (typeof val === "object") return JSON.stringify(val, null, 2)
  return String(val)
}

function DiffEntryRow({ entry, type }: { entry: DiffEntry; type: "added" | "removed" | "changed" }) {
  const colors = {
    added: { bg: "bg-green-500/10", text: "text-green-600", badge: "bg-green-500/20 text-green-700" },
    removed: { bg: "bg-red-500/10", text: "text-red-600", badge: "bg-red-500/20 text-red-700" },
    changed: { bg: "bg-amber-500/10", text: "text-amber-600", badge: "bg-amber-500/20 text-amber-700" },
  }
  const c = colors[type]

  return (
    <div className={`${c.bg} rounded-md px-3 py-2 text-sm`}>
      <div className="flex items-center gap-2 mb-1">
        <Badge variant="outline" className={`text-[10px] ${c.badge} border-0`}>
          {type}
        </Badge>
        <code className={`font-mono text-xs ${c.text}`}>{entry.path}</code>
      </div>
      {type === "changed" && (
        <div className="grid grid-cols-2 gap-2 mt-1.5">
          <div className="text-xs">
            <span className="text-muted-foreground">old: </span>
            <code className="text-red-500 break-all">{formatValue(entry.old_value)}</code>
          </div>
          <div className="text-xs">
            <span className="text-muted-foreground">new: </span>
            <code className="text-green-500 break-all">{formatValue(entry.new_value)}</code>
          </div>
        </div>
      )}
      {type === "added" && entry.new_value !== undefined && (
        <div className="text-xs mt-1">
          <code className="text-green-500 break-all">{formatValue(entry.new_value)}</code>
        </div>
      )}
      {type === "removed" && entry.old_value !== undefined && (
        <div className="text-xs mt-1">
          <code className="text-red-500 break-all">{formatValue(entry.old_value)}</code>
        </div>
      )}
    </div>
  )
}

// The settings keys whose values differ, with each side; undefined where a
// side has no such key.
function settingChanges(settings: PlanDiff["settings"]): { key: string; from: unknown; to: unknown }[] {
  if (!settings) return []
  const from = settings.from ?? {}
  const to = settings.to ?? {}
  const keys = [...new Set([...Object.keys(from), ...Object.keys(to)])].sort()
  return keys
    .filter((k) => !(k in from && k in to && JSON.stringify(from[k]) === JSON.stringify(to[k])))
    .map((k) => ({ key: k, from: k in from ? from[k] : undefined, to: k in to ? to[k] : undefined }))
}

function planChangeCount(plans: PlanDiff | undefined): number {
  if (!plans) return 0
  return (plans.mode.from !== plans.mode.to ? 1 : 0) + settingChanges(plans.settings).length + plans.revisions.length
}

// What a promotion changes of the target's plans: the deployment's mode,
// its technical settings, and the revision served of each plan.
function PlanChanges({ plans }: { plans: PlanDiff }) {
  const t = useTranslations("promotions")
  const mode = (m: string) => t(`plans.modes.${["plans", "legacy", "unknown", "none"].includes(m) ? m : "unknown"}`)
  const value = (v: unknown) => (v === undefined ? t("plans.absent") : formatValue(v))
  const settings = settingChanges(plans.settings)
  return (
    <div className="space-y-2 rounded-md border p-3 text-sm">
      <p className="font-medium">{t("plans.title")}</p>
      <p className="text-xs">
        <span className="text-muted-foreground">{t("plans.mode")}: </span>
        <span className={plans.mode.from !== plans.mode.to ? "text-amber-600" : undefined}>
          {mode(plans.mode.from)} → {mode(plans.mode.to)}
        </span>
      </p>
      {settings.length > 0 && (
        <div className="space-y-1 text-xs">
          <p className="text-muted-foreground">{t("plans.settings")}</p>
          {settings.map((c) => (
            <div key={c.key} className="grid grid-cols-[auto_1fr] gap-2 rounded bg-amber-500/10 px-2 py-1">
              <code className="font-mono">{c.key}</code>
              <span>
                <code className="text-red-500 break-all">{value(c.from)}</code>
                {" → "}
                <code className="text-green-500 break-all">{value(c.to)}</code>
              </span>
            </div>
          ))}
        </div>
      )}
      {plans.revisions.length > 0 && (
        <div className="space-y-1 text-xs">
          <p className="text-muted-foreground">{t("plans.revisions")}</p>
          {plans.revisions.map((r) => (
            <div key={r.plan_id} className="flex flex-wrap items-center gap-2 rounded bg-muted/50 px-2 py-1">
              <code className="font-mono">{r.plan_id}</code>
              <span>
                {r.from === null
                  ? t("plans.added", { revision: r.to ?? "" })
                  : r.to === null
                    ? t("plans.removed", { revision: r.from })
                    : t("plans.changed", { from: r.from, to: r.to })}
              </span>
            </div>
          ))}
        </div>
      )}
    </div>
  )
}

export function DiffViewer({ diff }: { diff: DiffResult }) {
  const t = useTranslations("promotions")
  const planChanges = planChangeCount(diff.plans)
  const totalChanges =
    (diff.added?.length || 0) + (diff.removed?.length || 0) + (diff.changed?.length || 0) + planChanges

  if (totalChanges === 0) {
    return (
      <div className="text-center py-6 text-sm text-muted-foreground">
        {t("noDifferences")}
      </div>
    )
  }

  return (
    <div className="space-y-2">
      <div className="flex items-center gap-3 text-xs text-muted-foreground mb-3">
        {(diff.added?.length || 0) > 0 && (
          <span className="text-green-600">+{diff.added!.length} added</span>
        )}
        {(diff.removed?.length || 0) > 0 && (
          <span className="text-red-600">-{diff.removed!.length} removed</span>
        )}
        {(diff.changed?.length || 0) > 0 && (
          <span className="text-amber-600">~{diff.changed!.length} changed</span>
        )}
      </div>
      {diff.added?.map((e, i) => (
        <DiffEntryRow key={`a-${i}`} entry={e} type="added" />
      ))}
      {diff.removed?.map((e, i) => (
        <DiffEntryRow key={`r-${i}`} entry={e} type="removed" />
      ))}
      {diff.changed?.map((e, i) => (
        <DiffEntryRow key={`c-${i}`} entry={e} type="changed" />
      ))}
      {diff.plans && planChanges > 0 && <PlanChanges plans={diff.plans} />}
    </div>
  )
}

// Why a promotion cannot run as the target was when it was asked: the
// refusal it recorded, or, for one recorded before refusals were, a mode
// change no publication allows (a deployment's mode tells the target's
// adhesion). A target without a deployment may have adhered: nothing is
// inferred from it.
function previewReason(diff?: DiffResult | null): string | undefined {
  if (diff?.plans_refusal) return diff.plans_refusal
  const mode = diff?.plans?.mode
  if (mode?.from === "legacy" && mode.to === "plans") return "adhere_target"
  if (mode?.from === "plans" && mode.to === "legacy") return "legacy_target"
  return undefined
}

/** Whether a promotion can run as the target was when it was asked (see plans_refusal). */
export function promotionRunnable(diff?: DiffResult | null): boolean {
  return !previewReason(diff)
}

/**
 * What a promotion changes, as recorded when it was asked. A target
 * without a deployment of the API (target_absent) shows that, and the
 * plans the promotion would serve there. One that cannot run as the target
 * is (plans_refusal) shows them as a preview, with what to do first. An
 * older promotion that recorded nothing keeps the older notice.
 */
export function PromotionChanges({ diff }: { diff?: DiffResult | null }) {
  const t = useTranslations("promotions")
  if (!diff) {
    return <div className="text-center py-4 text-sm text-muted-foreground">{t("noPreviousDeployment")}</div>
  }
  const refusal = previewReason(diff)
  const known = ["adhere_target", "legacy_target", "unrecorded"]
  return (
    <div className="space-y-2">
      {diff.target_absent && <p className="text-sm text-muted-foreground">{t("targetAbsent")}</p>}
      {refusal && (
        <p role="note" className="rounded-md border border-amber-500/40 bg-amber-500/10 p-3 text-sm">
          {t(`plansRefusal.${known.includes(refusal) ? refusal : "unrecorded"}`)}
        </p>
      )}
      <h4 className="text-sm font-medium mb-2">{refusal ? t("preview") : t("changes")}</h4>
      <DiffViewer diff={diff} />
    </div>
  )
}
