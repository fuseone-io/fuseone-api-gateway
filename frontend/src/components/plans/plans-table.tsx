// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { Plus } from "lucide-react"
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
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { useEnvironmentStore } from "@/stores/environment-store"
import { ApiError } from "@/lib/api-client"
import { usePlansStore } from "@/stores/plans-store"
import type { Plan, PlanStatus } from "@/types/plans"

type Action = "publish" | "deprecate" | "close"

// What each status allows (the plans_status_transition trigger): staging
// to published, published to deprecated or closed, deprecated to closed. A
// keyless plan is closed, never deprecated.
const ACTIONS: Record<PlanStatus, Action[]> = {
  staging: ["publish"],
  published: ["deprecate", "close"],
  deprecated: ["close"],
  closed: [],
}

const actionsOf = (p: Plan): Action[] =>
  ACTIONS[p.status].filter((a) => !(a === "deprecate" && p.security === "keyless"))

const STATUS_CLASS: Record<PlanStatus, string> = {
  staging: "bg-slate-500/15 text-slate-600 border-slate-500/30",
  published: "bg-green-500/15 text-green-600 border-green-500/30",
  deprecated: "bg-amber-500/15 text-amber-600 border-amber-500/30",
  closed: "bg-red-500/15 text-red-600 border-red-500/30",
}

const SLUG = /^[a-z0-9]([a-z0-9-]{0,98}[a-z0-9])?$/

export function PlansTable() {
  const t = useTranslations("apiPlans")
  const plans = usePlansStore((s) => s.plans)
  const failure = usePlansStore((s) => s.errors.plans)
  const stale = usePlansStore((s) => s.plansStale)
  const reloadPlans = usePlansStore((s) => s.reloadPlans)
  const environmentId = usePlansStore((s) => s.environmentId)
  const environments = useEnvironmentStore((s) => s.environments)
  const [closing, setClosing] = useState<Plan | null>(null)
  const planAction = usePlansStore((s) => s.planAction)
  const createPlan = usePlansStore((s) => s.createPlan)
  const [busy, setBusy] = useState<string | null>(null)
  const [creating, setCreating] = useState(false)
  const [draft, setDraft] = useState({ slug: "", name: "", security: "api_key", validation: "manual" })

  const envName = (id: string) => environments.find((e) => e.id === id)?.name ?? id
  const deployedHere = (p: Plan) => p.deployments?.find((d) => d.environment_id === environmentId)?.revision

  const run = async (p: Plan, action: Action) => {
    // Closing ends the plan's subscriptions and keys in every environment:
    // it asks first, showing where the plan is served.
    if (action === "close") {
      setClosing(p)
      return
    }
    setBusy(p.id)
    try {
      await planAction(p.id, action)
      toast.success(t(`toasts.${action}`))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err))
    } finally {
      setBusy(null)
    }
  }

  // Closes the plan as the dialog shows it: its version is the condition,
  // so a plan that moved since (a deployment, a promotion) is not closed
  // on a stale confirmation, and the dialog shows it again as it is now.
  const confirmClose = async (shown: Plan) => {
    setBusy(shown.id)
    try {
      await planAction(shown.id, "close", shown.version)
      setClosing(null)
      toast.success(t("toasts.close"))
    } catch (err) {
      if (err instanceof ApiError && err.status === 412) {
        await reloadPlans()
        const now = usePlansStore.getState().plans.find((x) => x.id === shown.id)
        setClosing(now && now.status !== "closed" ? now : null)
        toast.error(t("plans.closeChanged"))
      } else {
        toast.error(err instanceof Error ? err.message : String(err))
      }
    } finally {
      setBusy(null)
    }
  }

  const create = async () => {
    try {
      await createPlan(draft)
      toast.success(t("toasts.created"))
      setCreating(false)
      setDraft({ slug: "", name: "", security: "api_key", validation: "manual" })
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err))
    }
  }

  const sorted = [...plans].sort((a, b) => a.position - b.position || a.slug.localeCompare(b.slug))

  return (
    <Card>
      <CardHeader className="flex flex-row items-center justify-between space-y-0">
        <CardTitle className="text-base">{t("plans.title")}</CardTitle>
        <Button size="sm" variant="outline" onClick={() => setCreating(true)}>
          <Plus className="mr-1 h-4 w-4" />
          {t("plans.new")}
        </Button>
      </CardHeader>
      <CardContent className="space-y-3">
        <p className="text-xs text-muted-foreground">{t("plans.publishHelp")}</p>
        {stale && <p className="text-xs text-destructive">{t("plans.stale")}</p>}
        {failure ? (
          <p className="text-sm text-muted-foreground">{t(failure === "forbidden" ? "plans.forbidden" : "plans.failed")}</p>
        ) : sorted.length === 0 ? (
          <p className="text-sm text-muted-foreground">{t("plans.empty")}</p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t("plans.slug")}</TableHead>
                <TableHead>{t("plans.name")}</TableHead>
                <TableHead>{t("plans.security")}</TableHead>
                <TableHead>{t("plans.validation")}</TableHead>
                <TableHead>{t("plans.status")}</TableHead>
                <TableHead>{t("plans.available")}</TableHead>
                <TableHead>{t("plans.deployed")}</TableHead>
                <TableHead />
              </TableRow>
            </TableHeader>
            <TableBody>
              {sorted.map((p) => (
                <TableRow key={p.id}>
                  <TableCell className="font-mono text-xs">{p.slug}</TableCell>
                  <TableCell>{p.name}</TableCell>
                  <TableCell>{t(`plans.securityOptions.${p.security}`)}</TableCell>
                  <TableCell>{t(`plans.validationOptions.${p.validation}`)}</TableCell>
                  <TableCell>
                    <Badge variant="outline" className={STATUS_CLASS[p.status]}>
                      {t(`plans.statuses.${p.status}`)}
                    </Badge>
                  </TableCell>
                  <TableCell data-testid="available-revision">{p.latest_revision ?? "—"}</TableCell>
                  <TableCell data-testid="deployed-revision">{deployedHere(p) ?? t("plans.notDeployed")}</TableCell>
                  <TableCell className="space-x-1 text-right">
                    {actionsOf(p).map((a) => (
                      <Button key={a} size="sm" variant="ghost" disabled={busy === p.id} onClick={() => run(p, a)}>
                        {t(`actions.${a}`)}
                      </Button>
                    ))}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </CardContent>

      <Dialog open={closing !== null} onOpenChange={(open) => { if (!open) setClosing(null) }}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{t("plans.closeTitle", { name: closing?.name ?? "" })}</DialogTitle>
            <DialogDescription>{t("plans.closeDescription")}</DialogDescription>
          </DialogHeader>
          {closing?.deployments?.length ? (
            <ul className="list-disc space-y-1 pl-5 text-sm">
              {closing.deployments.map((d) => (
                <li key={d.environment_id}>
                  <span>{envName(d.environment_id)}</span>
                </li>
              ))}
            </ul>
          ) : (
            <p className="text-sm text-muted-foreground">{t("plans.closeNowhere")}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setClosing(null)}>
              {t("cancel")}
            </Button>
            <Button variant="destructive" disabled={busy === closing?.id}
              onClick={() => { if (closing) void confirmClose(closing) }}>
              {t("plans.confirmClose")}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={creating} onOpenChange={setCreating}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{t("plans.new")}</DialogTitle>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1.5">
              <Label htmlFor="plan-slug">{t("plans.slug")}</Label>
              <Input id="plan-slug" value={draft.slug} onChange={(e) => setDraft({ ...draft, slug: e.target.value })} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="plan-name">{t("plans.name")}</Label>
              <Input id="plan-name" value={draft.name} onChange={(e) => setDraft({ ...draft, name: e.target.value })} />
            </div>
            <div className="space-y-1.5">
              <Label>{t("plans.security")}</Label>
              <Select value={draft.security} onValueChange={(v) => setDraft({ ...draft, security: v })}>
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="api_key">{t("plans.securityOptions.api_key")}</SelectItem>
                  <SelectItem value="keyless">{t("plans.securityOptions.keyless")}</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1.5">
              <Label>{t("plans.validation")}</Label>
              <Select value={draft.validation} onValueChange={(v) => setDraft({ ...draft, validation: v })}>
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="manual">{t("plans.validationOptions.manual")}</SelectItem>
                  <SelectItem value="auto">{t("plans.validationOptions.auto")}</SelectItem>
                </SelectContent>
              </Select>
              <p className="text-xs text-muted-foreground">{t("plans.openAccessHelp")}</p>
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setCreating(false)}>
              {t("cancel")}
            </Button>
            <Button onClick={create} disabled={!SLUG.test(draft.slug) || draft.name.trim() === ""}>
              {t("plans.create")}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </Card>
  )
}
