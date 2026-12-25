// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useMemo, useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { Plus, Pencil, Trash2, MoreHorizontal, Waypoints, ArrowDown } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { Textarea } from "@/components/ui/textarea"
import { Checkbox } from "@/components/ui/checkbox"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Skeleton } from "@/components/ui/skeleton"
import { PageHeader } from "@/components/page-header"
import { usePlatformFlowStore } from "@/stores/platform-flow-store"
import {
  FLOW_METHODS,
  emptyFlowForm,
  executionOrder,
  flowFromForm,
  formFromFlow,
  isSystemFlow,
  GLOBAL_POLICY_PRIORITY,
  type FlowField,
  type FlowForm,
} from "@/lib/platform-flows"
import type { PlatformFlow } from "@/types/platform-flow"

function conditions(f: PlatformFlow, any: string): string[] {
  const out = [
    ...(f.hosts ?? []),
    ...(f.methods?.length ? [f.methods.join(" ")] : []),
    ...(f.uris ?? []),
    ...(f.vars?.length ? ["vars"] : []),
  ]
  return out.length ? out : [any]
}

export default function PlatformFlowsPage() {
  const t = useTranslations("platformFlows")
  const tc = useTranslations("common")
  const { flows, loading, fetchFlows, saveFlow, createFlow, deleteFlow } = usePlatformFlowStore()
  // Local, short-lived UI state: the open editor and the pending deletion.
  const [editing, setEditing] = useState<{ form: FlowForm; isNew: boolean } | null>(null)
  const [invalid, setInvalid] = useState<FlowField | null>(null)
  const [saving, setSaving] = useState(false)
  const [deleteId, setDeleteId] = useState<string | null>(null)

  useEffect(() => {
    fetchFlows().catch((err) => toast.error(err.message))
  }, [fetchFlows])

  const ordered = useMemo(() => executionOrder(flows), [flows])
  const disabled = useMemo(() => flows.filter((f) => (f.status ?? 1) !== 1), [flows])
  const pre = ordered.filter((f) => f.stage !== "post")
  const post = ordered.filter((f) => f.stage === "post")

  const set = (patch: Partial<FlowForm>) =>
    setEditing((e) => (e ? { ...e, form: { ...e.form, ...patch } } : e))

  const handleSave = async () => {
    if (!editing) return
    const r = flowFromForm(editing.form)
    if (!r.ok) {
      setInvalid(r.field)
      return
    }
    if (editing.isNew && flows.some((f) => f.id === r.flow.id)) {
      setInvalid("id")
      return
    }
    setSaving(true)
    try {
      await (editing.isNew ? createFlow(r.flow) : saveFlow(r.flow))
      toast.success(t("saved"))
      setEditing(null)
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("saveFailed"))
    } finally {
      setSaving(false)
    }
  }

  const handleDelete = async () => {
    if (!deleteId) return
    try {
      await deleteFlow(deleteId)
      toast.success(t("deleted"))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("deleteFailed"))
    } finally {
      setDeleteId(null)
    }
  }

  const open = (form: FlowForm, isNew: boolean) => {
    setInvalid(null)
    setEditing({ form, isNew })
  }

  const row = (f: PlatformFlow, step?: number) => {
    const plugins = Object.keys(f.plugins ?? {})
    const off = (f.status ?? 1) !== 1
    return (
      <TableRow key={f.id} className={off ? "opacity-60" : undefined}>
        <TableCell className="w-[48px] text-muted-foreground tabular-nums">{step ?? "–"}</TableCell>
        <TableCell>
          <div className="font-medium">{f.name || f.id}</div>
          {f.name && <div className="font-mono text-xs text-muted-foreground">{f.id}</div>}
          {isSystemFlow(f) && (
            <Badge variant="outline" className="mt-1 text-[10px]">
              {t("systemFlow")}
            </Badge>
          )}
        </TableCell>
        <TableCell>
          <Badge variant={f.stage === "post" ? "outline" : "secondary"}>
            {f.stage === "post" ? t("stagePost") : t("stagePre")}
          </Badge>
        </TableCell>
        <TableCell className="tabular-nums">
          {(f.priority ?? 0) >= GLOBAL_POLICY_PRIORITY ? t("priorityFirst") : (f.priority ?? 0)}
        </TableCell>
        <TableCell>
          <div className="flex flex-wrap gap-1">
            {conditions(f, t("anyRoute")).map((c) => (
              <Badge key={c} variant="outline" className="font-mono text-xs font-normal">
                {c}
              </Badge>
            ))}
          </div>
        </TableCell>
        <TableCell>
          <div className="flex flex-wrap gap-1">
            {plugins.length === 0 ? (
              <span className="text-muted-foreground">0</span>
            ) : (
              plugins.map((p) => (
                <Badge key={p} variant="secondary" className="text-xs">
                  {p}
                </Badge>
              ))
            )}
          </div>
        </TableCell>
        <TableCell>
          {off ? (
            <Badge variant="outline">{t("disabled")}</Badge>
          ) : (
            <Badge className="bg-emerald-600/15 text-emerald-700 dark:text-emerald-400 hover:bg-emerald-600/15">
              {t("enabled")}
            </Badge>
          )}
        </TableCell>
        <TableCell>
          {isSystemFlow(f) ? (
            <span className="text-xs text-muted-foreground">{t("managedByPlatform")}</span>
          ) : (
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="icon" className="h-8 w-8">
                <MoreHorizontal className="h-4 w-4" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              <DropdownMenuItem onClick={() => open(formFromFlow(f), false)}>
                <Pencil className="mr-2 h-4 w-4" />
                {tc("edit")}
              </DropdownMenuItem>
              <DropdownMenuItem className="text-destructive" onClick={() => setDeleteId(f.id)}>
                <Trash2 className="mr-2 h-4 w-4" />
                {tc("delete")}
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
          )}
        </TableCell>
      </TableRow>
    )
  }

  const routeRow = (
    <TableRow className="bg-muted/40 hover:bg-muted/40">
      <TableCell />
      <TableCell colSpan={7} className="text-sm text-muted-foreground">
        <div className="flex items-center gap-2">
          <ArrowDown className="h-4 w-4" />
          {t("routePolicies")}
        </div>
      </TableCell>
    </TableRow>
  )

  const form = editing?.form
  const fieldError = (field: FlowField) =>
    invalid === field ? <p className="text-xs text-destructive">{t(`invalid.${field}`)}</p> : null

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("title")}
        description={t("description")}
        icon={<Waypoints className="h-6 w-6" />}
        actions={
          <Button onClick={() => open(emptyFlowForm(), true)}>
            <Plus className="mr-2 h-4 w-4" />
            {t("newFlow")}
          </Button>
        }
      />

      <p className="max-w-3xl text-sm text-muted-foreground">{t("explanation")}</p>

      <div className="overflow-hidden rounded-xl border bg-card shadow-sm">
        <Table>
          <TableHeader>
            <TableRow className="bg-muted/50 hover:bg-muted/50">
              <TableHead>#</TableHead>
              <TableHead>{t("name")}</TableHead>
              <TableHead>{t("stage")}</TableHead>
              <TableHead>{t("priority")}</TableHead>
              <TableHead>{t("conditions")}</TableHead>
              <TableHead>{t("policies")}</TableHead>
              <TableHead>{t("status")}</TableHead>
              <TableHead className="w-[70px]" />
            </TableRow>
          </TableHeader>
          <TableBody>
            {loading && flows.length === 0 ? (
              Array.from({ length: 3 }).map((_, i) => (
                <TableRow key={i}>
                  {Array.from({ length: 8 }).map((_, j) => (
                    <TableCell key={j}>
                      <Skeleton className="h-4 w-full" />
                    </TableCell>
                  ))}
                </TableRow>
              ))
            ) : flows.length === 0 ? (
              <TableRow>
                <TableCell colSpan={8} className="py-12 text-center">
                  <div className="flex flex-col items-center gap-2">
                    <Waypoints className="h-8 w-8 text-muted-foreground" />
                    <p className="text-muted-foreground">{t("empty")}</p>
                    <Button variant="outline" size="sm" onClick={() => open(emptyFlowForm(), true)}>
                      {t("createFirst")}
                    </Button>
                  </div>
                </TableCell>
              </TableRow>
            ) : (
              <>
                {pre.map((f, i) => row(f, i + 1))}
                {routeRow}
                {post.map((f, i) => row(f, pre.length + i + 1))}
                {disabled.map((f) => row(f))}
              </>
            )}
          </TableBody>
        </Table>
      </div>

      <Dialog open={!!editing} onOpenChange={(o) => !o && setEditing(null)}>
        <DialogContent className="max-h-[90vh] overflow-y-auto sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle>{editing?.isNew ? t("newFlow") : t("editFlow")}</DialogTitle>
            <DialogDescription>{t("editorDescription")}</DialogDescription>
          </DialogHeader>
          {form && (
            <div className="grid gap-4">
              <div className="grid gap-4 sm:grid-cols-2">
                <div className="grid gap-1.5">
                  <Label htmlFor="flow-id">ID</Label>
                  <Input
                    id="flow-id"
                    value={form.id}
                    disabled={!editing?.isNew}
                    placeholder="deny-internal"
                    onChange={(e) => set({ id: e.target.value })}
                  />
                  {fieldError("id")}
                </div>
                <div className="grid gap-1.5">
                  <Label htmlFor="flow-name">{t("name")}</Label>
                  <Input id="flow-name" value={form.name} onChange={(e) => set({ name: e.target.value })} />
                </div>
                <div className="grid gap-1.5">
                  <Label>{t("stage")}</Label>
                  <Select value={form.stage} onValueChange={(v) => set({ stage: v as "pre" | "post" })}>
                    <SelectTrigger>
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="pre">{t("stagePreLong")}</SelectItem>
                      <SelectItem value="post">{t("stagePostLong")}</SelectItem>
                    </SelectContent>
                  </Select>
                </div>
                <div className="grid gap-1.5">
                  <Label htmlFor="flow-priority">{t("priority")}</Label>
                  <Input
                    id="flow-priority"
                    inputMode="numeric"
                    value={form.priority}
                    onChange={(e) => set({ priority: e.target.value })}
                  />
                  <p className="text-xs text-muted-foreground">{t("priorityHint")}</p>
                  {fieldError("priority")}
                </div>
              </div>

              <div className="flex items-center gap-2">
                <Switch id="flow-enabled" checked={form.enabled} onCheckedChange={(v) => set({ enabled: v })} />
                <Label htmlFor="flow-enabled">{t("enabled")}</Label>
              </div>

              <div className="grid gap-4 sm:grid-cols-2">
                <div className="grid gap-1.5">
                  <Label htmlFor="flow-uris">{t("uris")}</Label>
                  <Textarea
                    id="flow-uris"
                    rows={3}
                    className="font-mono text-sm"
                    placeholder="/internal/*"
                    value={form.uris}
                    onChange={(e) => set({ uris: e.target.value })}
                  />
                  {fieldError("uris")}
                </div>
                <div className="grid gap-1.5">
                  <Label htmlFor="flow-hosts">{t("hosts")}</Label>
                  <Textarea
                    id="flow-hosts"
                    rows={3}
                    className="font-mono text-sm"
                    placeholder="api.example.com"
                    value={form.hosts}
                    onChange={(e) => set({ hosts: e.target.value })}
                  />
                </div>
              </div>
              <p className="-mt-2 text-xs text-muted-foreground">{t("conditionsHint")}</p>

              <div className="grid gap-1.5">
                <Label>{t("methods")}</Label>
                <div className="flex flex-wrap gap-3">
                  {FLOW_METHODS.map((m) => (
                    <label key={m} className="flex items-center gap-1.5 font-mono text-sm">
                      <Checkbox
                        checked={form.methods.includes(m)}
                        onCheckedChange={(v) =>
                          set({
                            methods: v ? [...form.methods, m] : form.methods.filter((x) => x !== m),
                          })
                        }
                      />
                      {m}
                    </label>
                  ))}
                </div>
              </div>

              <div className="grid gap-1.5">
                <Label htmlFor="flow-vars">{t("vars")}</Label>
                <Input
                  id="flow-vars"
                  className="font-mono text-sm"
                  placeholder='[["http_x_debug", "==", "1"]]'
                  value={form.vars}
                  onChange={(e) => set({ vars: e.target.value })}
                />
                {fieldError("vars")}
              </div>

              <div className="grid gap-1.5">
                <Label htmlFor="flow-plugins">{t("policiesJson")}</Label>
                <Textarea
                  id="flow-plugins"
                  rows={8}
                  className="font-mono text-sm"
                  value={form.plugins}
                  onChange={(e) => set({ plugins: e.target.value })}
                />
                <p className="text-xs text-muted-foreground">{t("policiesHint")}</p>
                {fieldError("plugins")}
              </div>
            </div>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setEditing(null)}>
              {tc("cancel")}
            </Button>
            <Button onClick={handleSave} disabled={saving}>
              {saving ? t("saving") : tc("save")}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <AlertDialog open={!!deleteId} onOpenChange={() => setDeleteId(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("deleteTitle")}</AlertDialogTitle>
            <AlertDialogDescription>{t("deleteConfirm")}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{tc("cancel")}</AlertDialogCancel>
            <AlertDialogAction onClick={handleDelete}>{tc("delete")}</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}
