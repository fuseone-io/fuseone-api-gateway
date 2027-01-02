// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { KeyRound } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { IssuedPlanKeyDialog } from "@/components/plans/issued-key-dialog"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { api, ApiError } from "@/lib/api-client"
import { issuePlanKey } from "@/lib/issued-plan-keys"
import { usePlansStore } from "@/stores/plans-store"
import type { PlanKey, PlanSubscription, PlanSubscriptionStatus, SubscriptionAction } from "@/types/plans"

const DECISIONS: Record<PlanSubscriptionStatus, SubscriptionAction[]> = {
  pending: ["approve", "reject"],
  accepted: ["pause", "close"],
  paused: ["resume", "close"],
  rejected: [],
  closed: [],
}

const STATUS_CLASS: Record<PlanSubscriptionStatus, string> = {
  pending: "bg-amber-500/15 text-amber-600 border-amber-500/30",
  accepted: "bg-green-500/15 text-green-600 border-green-500/30",
  paused: "bg-slate-500/15 text-slate-600 border-slate-500/30",
  rejected: "bg-red-500/15 text-red-600 border-red-500/30",
  closed: "bg-red-500/15 text-red-600 border-red-500/30",
}

// What a key's state reads as now: revoked, past its validity, in the
// grace a rotation left it, past that grace, or active.
function keyState(k: PlanKey, t: ReturnType<typeof useTranslations>, now = Date.now()): string {
  const at = (v: string) => new Date(v).toLocaleString()
  if (k.revoked_at) return t("keys.revokedState")
  if (k.expires_at && Date.parse(k.expires_at) <= now) return t("keys.expiredState")
  if (k.grace_until) {
    return Date.parse(k.grace_until) > now ? t("keys.graceState", { until: at(k.grace_until) }) : t("keys.replacedState")
  }
  return k.expires_at ? t("keys.activeUntil", { until: at(k.expires_at) }) : t("keys.activeState")
}

// A subscription's keys: their hint and dates, never the key. Mounted per
// opening: what an earlier one read is not shown, nor acted on, again.
// sub is the subscription as the panel holds it now.
function KeysDialog({ sub, onClose }: {
  sub: PlanSubscription
  onClose: () => void
}) {
  const t = useTranslations("apiPlans")
  const subscriptionChanged = usePlansStore((s) => s.subscriptionChanged)
  // The keys read for this opening, or why they could not be.
  const [keys, setKeys] = useState<PlanKey[] | null>(null)
  const [failure, setFailure] = useState<"forbidden" | "failed" | null>(null)
  const id = sub.id

  useEffect(() => {
    let current = true
    api.listPlanKeys(id).then(
      (list) => { if (current) setKeys(list) },
      (err) => { if (current) setFailure(err instanceof ApiError && err.status === 403 ? "forbidden" : "failed") },
    )
    return () => { current = false }
  }, [id])

  const revoke = async (k: PlanKey) => {
    try {
      const revoked = await api.revokePlanKey(k.id)
      setKeys((list) => list && list.map((x) => (x.id === k.id ? revoked : x)))
      await subscriptionChanged(id)
      toast.success(t("keys.revoked"))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err))
    }
  }

  const rotate = async () => {
    // As the panel holds it when asked: only an accepted subscription.
    const { subscriptions, errors } = usePlansStore.getState()
    const cur = errors.subscriptions ? undefined : subscriptions.find((x) => x.id === id)
    if (!cur || cur.status !== "accepted") return
    try {
      onClose()
      await issuePlanKey(id, cur.version, true)
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err))
    }
  }

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose() }}>
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>{t("keys.manageTitle")}</DialogTitle>
          <DialogDescription>{t("keys.manageDescription")}</DialogDescription>
        </DialogHeader>
        {failure ? (
          <p className="text-sm text-muted-foreground">{t(failure === "forbidden" ? "keys.forbidden" : "keys.failed")}</p>
        ) : keys === null ? (
          <p className="text-sm text-muted-foreground">{t("loading")}</p>
        ) : keys.length === 0 ? (
          <p className="text-sm text-muted-foreground">{t("keys.none")}</p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t("keys.hint")}</TableHead>
                <TableHead>{t("keys.created")}</TableHead>
                <TableHead>{t("keys.state")}</TableHead>
                <TableHead />
              </TableRow>
            </TableHeader>
            <TableBody>
              {keys.map((k) => (
                <TableRow key={k.id}>
                  <TableCell className="font-mono text-xs">…{k.hint}</TableCell>
                  <TableCell className="text-xs">{new Date(k.created_at).toLocaleString()}</TableCell>
                  <TableCell className="text-xs">
                    {keyState(k, t)}
                  </TableCell>
                  <TableCell className="text-right">
                    {!k.revoked_at && (
                      <Button size="sm" variant="ghost" onClick={() => revoke(k)}>
                        {t("keys.revoke")}
                      </Button>
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        <DialogFooter>
          {keys !== null && sub.status === "accepted" && (
            <Button variant="outline" onClick={rotate}>
              {t("keys.rotate")}
            </Button>
          )}
          <Button onClick={onClose}>{t("keys.done")}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

export function SubscriptionsTable() {
  const t = useTranslations("apiPlans")
  const plans = usePlansStore((s) => s.plans)
  const subscriptions = usePlansStore((s) => s.subscriptions)
  const applications = usePlansStore((s) => s.applications)
  const decide = usePlansStore((s) => s.decide)
  const requestSubscription = usePlansStore((s) => s.requestSubscription)
  const errors = usePlansStore((s) => s.errors)
  const [busy, setBusy] = useState<string | null>(null)
  // The subscription whose keys are managed, by ID, and its opening: the
  // dialog shows it as the panel holds it now. Management ends when the
  // panel no longer shows it (refused, or not listed); a later read that
  // lists it again does not reopen it.
  const [managing, setManaging] = useState<{ id: string; opening: number } | null>(null)
  const managed = managing && !errors.subscriptions
    ? subscriptions.find((x) => x.id === managing.id) ?? null
    : null
  useEffect(() => {
    if (managing && !managed) setManaging(null)
  }, [managing, managed])
  const [choice, setChoice] = useState({ plan: "", application: "" })

  const planName = (id: string) => plans.find((p) => p.id === id)?.name ?? id
  const appName = (id: string) => applications.find((a) => a.id === id)?.name ?? id
  const open = plans.filter((p) => p.status === "published" && p.security === "api_key")
  const active = applications.filter((a) => a.status === "active")

  const act = async (sub: PlanSubscription, action: SubscriptionAction) => {
    setBusy(sub.id)
    try {
      await decide(sub.id, action)
      toast.success(t(`subscriptions.toasts.${action}`))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err))
    } finally {
      setBusy(null)
    }
  }

  const issue = async (sub: PlanSubscription) => {
    setBusy(sub.id)
    try {
      await issuePlanKey(sub.id, sub.version, false)
    } catch (err) {
      const exists = err instanceof ApiError && err.code === "KEY_EXISTS"
      toast.error(exists ? t("keys.exists") : err instanceof Error ? err.message : String(err))
    } finally {
      setBusy(null)
    }
  }

  const request = async () => {
    try {
      await requestSubscription(choice.plan, choice.application)
      toast.success(t("subscriptions.toasts.requested"))
      setChoice({ plan: "", application: "" })
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err))
    }
  }

  return (
    <Card>
      <CardHeader className="space-y-3">
        <CardTitle className="text-base">{t("subscriptions.title")}</CardTitle>
        <div className="flex flex-wrap items-center gap-2">
          <Select value={choice.plan} onValueChange={(v) => setChoice({ ...choice, plan: v })}>
            <SelectTrigger className="w-48" aria-label={t("subscriptions.selectPlan")}>
              <SelectValue placeholder={t("subscriptions.selectPlan")} />
            </SelectTrigger>
            <SelectContent>
              {open.map((p) => (
                <SelectItem key={p.id} value={p.id}>{p.name}</SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Select value={choice.application} onValueChange={(v) => setChoice({ ...choice, application: v })}>
            <SelectTrigger className="w-48" aria-label={t("subscriptions.selectApplication")}>
              <SelectValue placeholder={t("subscriptions.selectApplication")} />
            </SelectTrigger>
            <SelectContent>
              {active.map((a) => (
                <SelectItem key={a.id} value={a.id}>{a.name}</SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Button size="sm" variant="outline" disabled={!choice.plan || !choice.application} onClick={request}>
            {t("subscriptions.request")}
          </Button>
        </div>
        {errors.applications && (
          <p className="text-xs text-muted-foreground">
            {t(errors.applications === "forbidden" ? "subscriptions.applicationsForbidden" : "subscriptions.applicationsFailed")}
          </p>
        )}
      </CardHeader>
      <CardContent>
        {errors.subscriptions ? (
          <p className="text-sm text-muted-foreground">
            {t(errors.subscriptions === "forbidden" ? "subscriptions.forbidden" : "subscriptions.failed")}
          </p>
        ) : subscriptions.length === 0 ? (
          <p className="text-sm text-muted-foreground">{t("subscriptions.empty")}</p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t("subscriptions.application")}</TableHead>
                <TableHead>{t("subscriptions.plan")}</TableHead>
                <TableHead>{t("subscriptions.status")}</TableHead>
                <TableHead />
              </TableRow>
            </TableHeader>
            <TableBody>
              {subscriptions.map((s) => (
                <TableRow key={s.id}>
                  <TableCell>{appName(s.application_id)}</TableCell>
                  <TableCell>{planName(s.plan_id)}</TableCell>
                  <TableCell>
                    <Badge variant="outline" className={STATUS_CLASS[s.status]}>
                      {t(`subscriptions.statuses.${s.status}`)}
                    </Badge>
                  </TableCell>
                  <TableCell className="space-x-1 text-right">
                    {DECISIONS[s.status].map((a) => (
                      <Button key={a} size="sm" variant="ghost" disabled={busy === s.id} onClick={() => act(s, a)}>
                        {t(`subscriptions.${a}`)}
                      </Button>
                    ))}
                    {s.status === "accepted" && (
                      <Button size="sm" variant="ghost" disabled={busy === s.id} onClick={() => issue(s)}>
                        <KeyRound className="mr-1 h-3.5 w-3.5" />
                        {t("keys.issue")}
                      </Button>
                    )}
                    {s.status !== "pending" && (
                      <Button size="sm" variant="ghost" onClick={() => setManaging((m) => ({ id: s.id, opening: (m?.opening ?? 0) + 1 }))}>
                        {t("keys.manage")}
                      </Button>
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </CardContent>
      <IssuedPlanKeyDialog />
      {managing && managed && (
        <KeysDialog key={managing.opening} sub={managed} onClose={() => setManaging(null)} />
      )}
    </Card>
  )
}
