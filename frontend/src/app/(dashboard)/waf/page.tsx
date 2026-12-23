// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useMemo, useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { Plus, Pencil, Trash2, MoreHorizontal, ShieldAlert } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { Textarea } from "@/components/ui/textarea"
import { Checkbox } from "@/components/ui/checkbox"
import { ScrollArea } from "@/components/ui/scroll-area"
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
} from "@/components/ui/accordion"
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
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { WafEvents } from "@/components/waf/waf-events"
import { useWafProfileStore } from "@/stores/waf-profile-store"
import {
  CRS_GROUPS,
  bindingConflict,
  emptyWafForm,
  formFromProfile,
  pickerTargets,
  profileFromForm,
  targetOwners,
  type WafField,
  type WafForm,
} from "@/lib/waf-profiles"
import type { WafProfile, WafTarget } from "@/types/waf-profile"

const COLUMNS = 6

export default function WafPage() {
  const t = useTranslations("waf")
  const tc = useTranslations("common")
  const { profiles, routes, services, loading, fetchAll, saveProfile, createProfile, deleteProfile } =
    useWafProfileStore()
  // Local, short-lived UI state: the open editor and the pending deletion.
  const [editing, setEditing] = useState<{ form: WafForm; isNew: boolean } | null>(null)
  const [invalid, setInvalid] = useState<WafField | null>(null)
  const [saving, setSaving] = useState(false)
  const [deleteId, setDeleteId] = useState<string | null>(null)

  useEffect(() => {
    fetchAll().catch((err) => toast.error(err.message))
  }, [fetchAll])

  const sorted = useMemo(() => [...profiles].sort((a, b) => a.id.localeCompare(b.id)), [profiles])

  const set = (patch: Partial<WafForm>) =>
    setEditing((e) => (e ? { ...e, form: { ...e.form, ...patch } } : e))

  const open = (form: WafForm, isNew: boolean) => {
    setInvalid(null)
    setEditing({ form, isNew })
  }

  const handleSave = async () => {
    if (!editing) return
    const r = profileFromForm(editing.form)
    if (!r.ok) {
      setInvalid(r.field)
      return
    }
    if (editing.isNew && profiles.some((p) => p.id === r.profile.id)) {
      setInvalid("id")
      return
    }
    const clash = bindingConflict(profiles, r.profile.id, r.profile.routes ?? [], r.profile.services ?? [])
    if (clash) {
      toast.error(
        t("conflict", {
          kind: clash.kind === "route" ? t("kindRoute") : t("kindService"),
          id: clash.id,
          profile: clash.profile,
        }),
      )
      return
    }
    setSaving(true)
    try {
      await (editing.isNew ? createProfile(r.profile) : saveProfile(r.profile))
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
      await deleteProfile(deleteId)
      toast.success(t("deleted"))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("deleteFailed"))
    } finally {
      setDeleteId(null)
    }
  }

  // labels by id: a profile row names many, the catalog may hold thousands
  const labels = useMemo(() => {
    const m = new Map<string, string>()
    for (const x of [...routes, ...services]) m.set(x.id, x.label)
    return m
  }, [routes, services])
  const label = (_list: WafTarget[], id: string) => labels.get(id) ?? id

  const row = (p: WafProfile) => {
    const left = p.exclude ?? []
    const named = [
      ...(p.routes ?? []).map((id) => label(routes, id)),
      ...(p.services ?? []).map((id) => label(services, id)),
    ]
    return (
      <TableRow key={p.id}>
        <TableCell>
          <div className="font-medium">{p.name || p.id}</div>
          {p.name && <div className="font-mono text-xs text-muted-foreground">{p.id}</div>}
        </TableCell>
        <TableCell>
          {p.mode === "block" ? (
            <Badge variant="destructive">{t("modeBlock")}</Badge>
          ) : (
            <Badge className="bg-amber-500/15 text-amber-700 hover:bg-amber-500/15 dark:text-amber-400">
              {t("modeDetect")}
            </Badge>
          )}
        </TableCell>
        <TableCell className="tabular-nums">
          {t("paranoiaShort")} {p.paranoia_level ?? 1}
        </TableCell>
        <TableCell>
          {left.length === 0 ? (
            <span className="text-muted-foreground">{t("none")}</span>
          ) : (
            <div className="flex flex-wrap gap-1">
              {left.map((g) => (
                <Badge key={g} variant="outline" className="font-mono text-xs font-normal">
                  {g}
                </Badge>
              ))}
            </div>
          )}
        </TableCell>
        <TableCell>
          {named.length === 0 ? (
            <span className="text-muted-foreground">{t("none")}</span>
          ) : (
            <div className="flex flex-wrap gap-1">
              {named.map((n, i) => (
                <Badge key={`${n}-${i}`} variant="secondary" className="text-xs">
                  {n}
                </Badge>
              ))}
            </div>
          )}
        </TableCell>
        <TableCell>
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button variant="ghost" size="icon" className="h-8 w-8">
                <MoreHorizontal className="h-4 w-4" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              <DropdownMenuItem onClick={() => open(formFromProfile(p), false)}>
                <Pencil className="mr-2 h-4 w-4" />
                {tc("edit")}
              </DropdownMenuItem>
              <DropdownMenuItem className="text-destructive" onClick={() => setDeleteId(p.id)}>
                <Trash2 className="mr-2 h-4 w-4" />
                {tc("delete")}
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </TableCell>
      </TableRow>
    )
  }

  const form = editing?.form
  const editingId = form?.id ?? ""
  const owners = useMemo(
    () => ({
      routes: targetOwners(profiles, "routes", editingId),
      services: targetOwners(profiles, "services", editingId),
    }),
    [profiles, editingId],
  )
  const fieldError = (field: WafField) =>
    invalid === field ? <p className="text-xs text-destructive">{t(`invalid.${field}`)}</p> : null

  /** Checkboxes for routes or services; those another profile names say which. */
  const picker = (kind: "routes" | "services", list: WafTarget[], empty: string) => {
    if (!form) return null
    const chosen = form[kind]
    const picked = new Set(chosen)
    const owner = (id: string) => owners[kind].get(id)
    const shown = pickerTargets(list, chosen)
    return (
      <div className="grid gap-1.5">
        <Label>{t(kind)}</Label>
        <ScrollArea className="h-40 rounded-md border">
          <div className="grid gap-1 p-2">
            {shown.length === 0 && <p className="p-2 text-sm text-muted-foreground">{empty}</p>}
            {shown.map((x) => {
              const other = owner(x.id)
              return (
                <label
                  key={x.id}
                  className={`flex items-center gap-2 rounded px-1 py-0.5 text-sm ${other ? "opacity-50" : ""}`}
                >
                  <Checkbox
                    checked={picked.has(x.id)}
                    disabled={!!other}
                    onCheckedChange={(v) =>
                      set({ [kind]: v ? [...chosen, x.id] : chosen.filter((c) => c !== x.id) })
                    }
                  />
                  <span className="truncate">{x.label}</span>
                  {x.detail && <span className="truncate font-mono text-xs text-muted-foreground">{x.detail}</span>}
                  {other && (
                    <span className="ml-auto shrink-0 text-xs text-muted-foreground">
                      {t("inProfile", { profile: other })}
                    </span>
                  )}
                  {x.missing && (
                    <span className="ml-auto shrink-0 text-xs text-destructive">{t("targetGone")}</span>
                  )}
                </label>
              )
            })}
          </div>
        </ScrollArea>
      </div>
    )
  }

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("title")}
        description={t("description")}
        icon={<ShieldAlert className="h-6 w-6" />}
        actions={
          <Button onClick={() => open(emptyWafForm(), true)}>
            <Plus className="mr-2 h-4 w-4" />
            {t("newProfile")}
          </Button>
        }
      />

      <Tabs defaultValue="profiles">
        <TabsList>
          <TabsTrigger value="profiles">{t("events.tabProfiles")}</TabsTrigger>
          <TabsTrigger value="events">{t("events.tabEvents")}</TabsTrigger>
        </TabsList>
        <TabsContent value="events" className="mt-4">
          <WafEvents />
        </TabsContent>
        <TabsContent value="profiles" className="mt-4 space-y-6">
          <p className="max-w-3xl text-sm text-muted-foreground">{t("explanation")}</p>

          <div className="overflow-hidden rounded-xl border bg-card shadow-sm">
            <Table>
              <TableHeader>
                <TableRow className="bg-muted/50 hover:bg-muted/50">
                  <TableHead>{t("name")}</TableHead>
                  <TableHead>{t("mode")}</TableHead>
                  <TableHead>{t("paranoia")}</TableHead>
                  <TableHead>{t("leftOut")}</TableHead>
                  <TableHead>{t("protects")}</TableHead>
                  <TableHead className="w-[70px]" />
                </TableRow>
              </TableHeader>
              <TableBody>
                {loading && profiles.length === 0 ? (
                  Array.from({ length: 3 }).map((_, i) => (
                    <TableRow key={i}>
                      {Array.from({ length: COLUMNS }).map((_, j) => (
                        <TableCell key={j}>
                          <Skeleton className="h-4 w-full" />
                        </TableCell>
                      ))}
                    </TableRow>
                  ))
                ) : profiles.length === 0 ? (
                  <TableRow>
                    <TableCell colSpan={COLUMNS} className="py-12 text-center">
                      <div className="flex flex-col items-center gap-2">
                        <ShieldAlert className="h-8 w-8 text-muted-foreground" />
                        <p className="text-muted-foreground">{t("empty")}</p>
                        <Button variant="outline" size="sm" onClick={() => open(emptyWafForm(), true)}>
                          {t("createFirst")}
                        </Button>
                      </div>
                    </TableCell>
                  </TableRow>
                ) : (
                  sorted.map(row)
                )}
              </TableBody>
            </Table>
          </div>
        </TabsContent>
      </Tabs>

      <Dialog open={!!editing} onOpenChange={(o) => !o && setEditing(null)}>
        <DialogContent className="max-h-[90vh] overflow-y-auto sm:max-w-3xl">
          <DialogHeader>
            <DialogTitle>{editing?.isNew ? t("newProfile") : t("editProfile")}</DialogTitle>
            <DialogDescription>{t("editorDescription")}</DialogDescription>
          </DialogHeader>
          {form && (
            <div className="grid gap-5">
              <div className="grid gap-4 sm:grid-cols-2">
                <div className="grid gap-1.5">
                  <Label htmlFor="waf-id">ID</Label>
                  <Input
                    id="waf-id"
                    value={form.id}
                    disabled={!editing?.isNew}
                    placeholder="public-apis"
                    onChange={(e) => set({ id: e.target.value })}
                  />
                  {fieldError("id")}
                </div>
                <div className="grid gap-1.5">
                  <Label htmlFor="waf-name">{t("name")}</Label>
                  <Input id="waf-name" value={form.name} onChange={(e) => set({ name: e.target.value })} />
                </div>
                <div className="grid gap-1.5 sm:col-span-2">
                  <Label htmlFor="waf-desc">{t("descriptionField")}</Label>
                  <Input id="waf-desc" value={form.desc} onChange={(e) => set({ desc: e.target.value })} />
                </div>
                <div className="grid min-w-0 gap-1.5">
                  <Label>{t("mode")}</Label>
                  <Select value={form.mode} onValueChange={(v) => set({ mode: v as "detect" | "block" })}>
                    <SelectTrigger className="w-full">
                      <SelectValue>{form.mode === "block" ? t("modeBlock") : t("modeDetect")}</SelectValue>
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="detect">{t("modeDetectLong")}</SelectItem>
                      <SelectItem value="block">{t("modeBlockLong")}</SelectItem>
                    </SelectContent>
                  </Select>
                  <p className="text-xs text-muted-foreground">{t("modeHint")}</p>
                </div>
                <div className="grid min-w-0 gap-1.5">
                  <Label>{t("paranoia")}</Label>
                  <Select value={form.paranoiaLevel} onValueChange={(v) => set({ paranoiaLevel: v })}>
                    <SelectTrigger className="w-full">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {["1", "2", "3", "4"].map((l) => (
                        <SelectItem key={l} value={l}>
                          {t("paranoiaShort")} {l}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <p className="text-xs text-muted-foreground">{t("paranoiaHint")}</p>
                </div>
              </div>

              <div className="grid gap-4 sm:grid-cols-2">
                {picker("routes", routes, t("noRoutes"))}
                {picker("services", services, t("noServices"))}
              </div>
              <p className="-mt-3 text-xs text-muted-foreground">{t("bindingsHint")}</p>

              <div className="grid gap-1.5">
                <Label>{t("groups")}</Label>
                <p className="text-xs text-muted-foreground">{t("groupsHint")}</p>
                <div className="grid gap-x-4 gap-y-1.5 sm:grid-cols-2">
                  {CRS_GROUPS.map((g) => (
                    <label key={g.id} className="flex items-center gap-2 text-sm">
                      <Checkbox
                        checked={!form.exclude.includes(g.id)}
                        onCheckedChange={(v) =>
                          set({ exclude: v ? form.exclude.filter((x) => x !== g.id) : [...form.exclude, g.id] })
                        }
                      />
                      <span className="font-mono text-xs text-muted-foreground">{g.id}</span>
                      <span>{t(`group.${g.key}`)}</span>
                      {g.stack && (
                        <Badge variant="outline" className="px-1 py-0 text-[10px]">
                          {t("stack")}
                        </Badge>
                      )}
                    </label>
                  ))}
                </div>
              </div>

              <Accordion type="single" collapsible>
                <AccordionItem value="advanced">
                  <AccordionTrigger>{t("advanced")}</AccordionTrigger>
                  <AccordionContent className="grid gap-4">
                    <div className="grid gap-1.5">
                      <Label htmlFor="waf-remove">{t("removeRules")}</Label>
                      <Textarea
                        id="waf-remove"
                        rows={3}
                        className="font-mono text-sm"
                        placeholder="920350"
                        value={form.removeRules}
                        onChange={(e) => set({ removeRules: e.target.value })}
                      />
                      <p className="text-xs text-muted-foreground">{t("removeRulesHint")}</p>
                      {fieldError("removeRules")}
                    </div>
                    <div className="grid gap-1.5">
                      <Label htmlFor="waf-directives">{t("directives")}</Label>
                      <Textarea
                        id="waf-directives"
                        rows={5}
                        className="font-mono text-sm"
                        placeholder='SecRuleUpdateTargetById 942100 "!ARGS:query"'
                        value={form.directives}
                        onChange={(e) => set({ directives: e.target.value })}
                      />
                      <p className="text-xs text-muted-foreground">{t("directivesHint")}</p>
                      {fieldError("directives")}
                    </div>
                    <div className="grid gap-4 sm:grid-cols-2">
                      <div className="grid gap-1.5">
                        <div className="flex items-center gap-2">
                          <Switch
                            id="waf-response"
                            checked={form.response}
                            onCheckedChange={(v) => set({ response: v })}
                          />
                          <Label htmlFor="waf-response">{t("response")}</Label>
                        </div>
                        <p className="text-xs text-muted-foreground">{t("responseHint")}</p>
                      </div>
                      <div className="grid gap-1.5">
                        <Label htmlFor="waf-body">{t("bodyLimit")}</Label>
                        <Input
                          id="waf-body"
                          inputMode="numeric"
                          placeholder="1024"
                          value={form.bodyLimitKiB}
                          onChange={(e) => set({ bodyLimitKiB: e.target.value })}
                        />
                        <p className="text-xs text-muted-foreground">{t("bodyLimitHint")}</p>
                        {fieldError("bodyLimit")}
                      </div>
                    </div>
                  </AccordionContent>
                </AccordionItem>
              </Accordion>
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
