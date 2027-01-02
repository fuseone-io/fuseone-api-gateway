// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { planErrorText } from "@/lib/plan-errors"
import { HardDrive, ShieldCheck } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Checkbox } from "@/components/ui/checkbox"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { usePlansStore } from "@/stores/plans-store"
import type { AdhereRequest, AdhesionBlocker, AdhesionWait } from "@/types/plans"

const STATE_CLASS: Record<string, string> = {
  none: "bg-slate-500/15 text-slate-600 border-slate-500/30",
  transition: "bg-amber-500/15 text-amber-600 border-amber-500/30",
  active: "bg-green-500/15 text-green-600 border-green-500/30",
}

const DEFAULT_WINDOW = 900

const MIB = 1024 * 1024

// The blockers the console names; any other is shown by its code.
const BLOCKER_CODES = new Set([
  "overlapping_route", "unbound_route", "route_match", "competing_authentication", "identity_write",
  "shared_cache", "local_reply", "offline_window", "legacy_portal_plans", "legacy_subscriptions",
  "bound_consumers", "keyless_plans",
])

// The API's adhesion to its plans in the active environment. The
// environment's first adhesion activates plans there: it needs the
// operator's statement that traffic nodes out of the gateways' view were
// retired, and no connected gateway serving it without plans.
export function AdhesionCard() {
  const t = useTranslations("apiPlans")
  const adhesion = usePlansStore((s) => s.adhesion)
  const adhere = usePlansStore((s) => s.adhere)
  const [open, setOpen] = useState(false)
  const [retired, setRetired] = useState(false)
  const [windowSeconds, setWindowSeconds] = useState(String(DEFAULT_WINDOW))
  const [sending, setSending] = useState(false)

  if (!adhesion) return null
  const env = adhesion.environment
  const activation = env.adhered_apis === 0
  const needsWindow = !env.offline_window_accepted
  const seconds = Number(windowSeconds)
  const windowValid = Number.isInteger(seconds) && seconds >= 300 && seconds <= 86400
  const held = activation && env.not_ready.length > 0
  const blockers = adhesion.blockers ?? []
  const ready = !held && blockers.length === 0 && (!activation || retired) && (!needsWindow || windowValid)

  const blocker = (b: AdhesionBlocker) =>
    `${b.resource}: ${BLOCKER_CODES.has(b.code) ? t(`adhesion.blockers.${b.code}`) : b.code}`

  // The environment's plans configuration near or at its budget.
  const snapshot = env.plans_snapshot?.level === "ok" ? undefined : env.plans_snapshot
  const snapshotValues = snapshot && {
    percent: Math.floor(snapshot.utilization * 100),
    free: `${(snapshot.free_bytes / MIB).toFixed(1)} MiB`,
    budget: `${Math.round(snapshot.budget_bytes / MIB)} MiB`,
  }

  const reason = (w: AdhesionWait) => `${w.data_plane || t("adhesion.noGateway")}: ${t(`adhesion.reasons.${w.reason}`)}`

  const show = () => {
    setRetired(false)
    setWindowSeconds(String(env.offline_window_seconds ?? DEFAULT_WINDOW))
    setOpen(true)
  }

  const confirm = async () => {
    const body: AdhereRequest = {}
    if (activation) body.unlisted_nodes_retired = true
    if (needsWindow) body.offline_window_seconds = seconds
    setSending(true)
    try {
      const done = await adhere(body)
      toast.success(done.activated ? t("adhesion.activated") : t("adhesion.adhered"))
      setOpen(false)
    } catch (err) {
      toast.error(planErrorText(err, t))
    } finally {
      setSending(false)
    }
  }

  return (
    <Card>
      <CardHeader className="flex flex-row items-start justify-between gap-4 space-y-0">
        <div className="space-y-1">
          <CardTitle className="flex items-center gap-2 text-base">
            <ShieldCheck className="h-4 w-4" />
            {t("adhesion.title")}
            <Badge variant="outline" className={STATE_CLASS[adhesion.state]}>
              {t(`adhesion.states.${adhesion.state}`)}
            </Badge>
          </CardTitle>
          <CardDescription>{t(`adhesion.describe.${adhesion.state}`)}</CardDescription>
        </div>
        <Button size="sm" onClick={show}>
          {activation ? t("adhesion.activate") : t("adhesion.adhere")}
        </Button>
      </CardHeader>
      {snapshot && snapshotValues && (
        <CardContent>
          <div
            className={snapshot.level === "full"
              ? "rounded-md border border-destructive/40 bg-destructive/5 p-3 text-sm"
              : "rounded-md border border-amber-500/40 bg-amber-500/5 p-3 text-sm"}
          >
            <p className="flex items-center gap-2 font-medium">
              <HardDrive className="h-4 w-4" />
              {t(`adhesion.snapshot.${snapshot.level}`, snapshotValues)}
            </p>
            <p className="mt-1 text-xs text-muted-foreground">{t(`adhesion.snapshot.reasons.${snapshot.reason}`)}</p>
          </div>
        </CardContent>
      )}
      {blockers.length > 0 && (
        <CardContent>
          <div className="rounded-md border border-destructive/40 bg-destructive/5 p-3 text-sm">
            <p className="font-medium">{t("adhesion.blocked")}</p>
            <ul className="mt-1 space-y-0.5">
              {blockers.map((b) => (
                <li key={`${b.code}-${b.resource}`}>{blocker(b)}</li>
              ))}
            </ul>
          </div>
        </CardContent>
      )}
      {adhesion.waiting.length > 0 && (
        <CardContent>
          <p className="text-xs font-medium text-muted-foreground">{t("adhesion.waiting")}</p>
          <ul className="mt-1 space-y-0.5 text-sm">
            {adhesion.waiting.map((w) => (
              <li key={`${w.data_plane}-${w.reason}`}>{reason(w)}</li>
            ))}
          </ul>
        </CardContent>
      )}

      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{activation ? t("adhesion.activateTitle") : t("adhesion.adhereTitle")}</DialogTitle>
            <DialogDescription>
              {activation ? t("adhesion.activateDescription") : t("adhesion.adhereDescription")}
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            {held && (
              <div className="rounded-md border border-destructive/40 bg-destructive/5 p-3 text-sm">
                <p className="font-medium">{t("adhesion.notReady")}</p>
                <ul className="mt-1 space-y-0.5">
                  {env.not_ready.map((w) => (
                    <li key={`${w.data_plane}-${w.reason}`}>{reason(w)}</li>
                  ))}
                </ul>
              </div>
            )}
            {needsWindow && (
              <div className="space-y-1.5">
                <Label htmlFor="adhesion-window">{t("adhesion.window")}</Label>
                <Input
                  id="adhesion-window"
                  type="number"
                  min={300}
                  max={86400}
                  value={windowSeconds}
                  onChange={(e) => setWindowSeconds(e.target.value)}
                />
                <p className="text-xs text-muted-foreground">{t("adhesion.windowHelp")}</p>
              </div>
            )}
            {activation && (
              <div className="flex items-start gap-2">
                <Checkbox
                  id="adhesion-retired"
                  checked={retired}
                  onCheckedChange={(v) => setRetired(v === true)}
                />
                <div className="space-y-1">
                  <Label htmlFor="adhesion-retired">{t("adhesion.retired")}</Label>
                  <p className="text-xs text-muted-foreground">{t("adhesion.retiredHelp")}</p>
                </div>
              </div>
            )}
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setOpen(false)}>
              {t("cancel")}
            </Button>
            <Button onClick={confirm} disabled={!ready || sending}>
              {t("adhesion.confirm")}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </Card>
  )
}
