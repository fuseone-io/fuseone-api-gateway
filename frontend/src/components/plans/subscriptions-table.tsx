// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { Copy, KeyRound } from "lucide-react"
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
import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { api, ApiError } from "@/lib/api-client"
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

// The key a subscription was just issued: shown once, here, and forgotten
// when the dialog closes. It never reaches a store.
function IssuedKeyDialog({ token, onDone }: { token: string | null; onDone: () => void }) {
  const t = useTranslations("apiPlans")
  return (
    <Dialog open={token !== null} onOpenChange={(open) => { if (!open) onDone() }}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{t("keys.title")}</DialogTitle>
          <DialogDescription>{t("keys.once")}</DialogDescription>
        </DialogHeader>
        <div className="flex gap-2">
          <Input readOnly value={token ?? ""} className="font-mono text-xs" aria-label={t("keys.title")} />
          <Button
            variant="outline"
            size="icon"
            aria-label={t("keys.copy")}
            onClick={() => {
              if (token) void navigator.clipboard?.writeText(token)
              toast.success(t("keys.copied"))
            }}
          >
            <Copy className="h-4 w-4" />
          </Button>
        </div>
        <DialogFooter>
          <Button onClick={onDone}>{t("keys.done")}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// A subscription's keys: their hint and dates, never the key.
function KeysDialog({ sub, onClose, onIssued }: {
  sub: PlanSubscription | null
  onClose: () => void
  onIssued: (token: string) => void
}) {
  const t = useTranslations("apiPlans")
  const subscriptionChanged = usePlansStore((s) => s.subscriptionChanged)
  // The keys read, with the subscription they were read for.
  const [read, setRead] = useState<{ id: string; keys: PlanKey[] } | null>(null)
  const id = sub?.id
  const keys = read && read.id === id ? read.keys : null
  const setKeys = (update: (list: PlanKey[]) => PlanKey[]) =>
    setRead((r) => (r && r.id === id ? { id: r.id, keys: update(r.keys) } : r))

  useEffect(() => {
    if (!id) return
    let current = true
    api.listPlanKeys(id).then(
      (list) => { if (current) setRead({ id, keys: list }) },
      (err) => { if (current) toast.error(err instanceof Error ? err.message : String(err)) },
    )
    return () => { current = false }
  }, [id])

  const revoke = async (k: PlanKey) => {
    try {
      const revoked = await api.revokePlanKey(k.id)
      setKeys((list) => list.map((x) => (x.id === k.id ? revoked : x)))
      if (sub) await subscriptionChanged(sub.id)
      toast.success(t("keys.revoked"))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err))
    }
  }

  const rotate = async () => {
    if (!sub) return
    try {
      const cur = usePlansStore.getState().subscriptions.find((x) => x.id === sub.id) ?? sub
      const issued = await api.issuePlanKey(sub.id, cur.version, { rotate: true })
      onClose()
      onIssued(issued.token)
      await subscriptionChanged(sub.id)
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err))
    }
  }

  return (
    <Dialog open={sub !== null} onOpenChange={(open) => { if (!open) onClose() }}>
      <DialogContent className="max-w-2xl">
        <DialogHeader>
          <DialogTitle>{t("keys.manageTitle")}</DialogTitle>
          <DialogDescription>{t("keys.manageDescription")}</DialogDescription>
        </DialogHeader>
        {keys === null ? (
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
                    {k.revoked_at ? t("keys.revokedState") : k.grace_until ? t("keys.graceState") : t("keys.activeState")}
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
          {sub?.status === "accepted" && (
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
  const subscriptionChanged = usePlansStore((s) => s.subscriptionChanged)
  const [busy, setBusy] = useState<string | null>(null)
  const [token, setToken] = useState<string | null>(null)
  const [managing, setManaging] = useState<PlanSubscription | null>(null)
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
      const issued = await api.issuePlanKey(sub.id, sub.version, { rotate: false })
      setToken(issued.token)
      await subscriptionChanged(sub.id)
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
      </CardHeader>
      <CardContent>
        {subscriptions.length === 0 ? (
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
                      <Button size="sm" variant="ghost" onClick={() => setManaging(s)}>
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
      <IssuedKeyDialog token={token} onDone={() => setToken(null)} />
      <KeysDialog sub={managing} onClose={() => setManaging(null)} onIssued={setToken} />
    </Card>
  )
}
