// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useMemo, useRef, useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { Plus, Pencil, Trash2, MoreHorizontal, ListChecks, Copy, Upload } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Textarea } from "@/components/ui/textarea"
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
import { useListStore } from "@/stores/list-store"
import {
  LIST_KINDS,
  MAX_ENTRIES,
  emptyListForm,
  formFromList,
  listFromForm,
  listReference,
  parseEntries,
  type ListForm,
} from "@/lib/lists"
import type { ListKind, NamedList } from "@/types/list"

const COLUMNS = 5

const PLACEHOLDER: Record<ListKind, string> = {
  ip: "10.1.0.0/16 # office\n192.0.2.7\n2001:db8::/32",
  country: "BR\nPT",
  string: "BadBot/1.0 # scraper",
}

export default function ListsPage() {
  const t = useTranslations("lists")
  const tc = useTranslations("common")
  const { lists, loading, fetchAll, saveList, createList, deleteList } = useListStore()
  // Local, short-lived UI state: the open editor and the pending deletion.
  const [editing, setEditing] = useState<{ form: ListForm; isNew: boolean } | null>(null)
  const [invalid, setInvalid] = useState<string | null>(null)
  const [saving, setSaving] = useState(false)
  const [deleteId, setDeleteId] = useState<string | null>(null)
  const file = useRef<HTMLInputElement>(null)

  useEffect(() => {
    fetchAll().catch((err) => toast.error(err.message))
  }, [fetchAll])

  const sorted = useMemo(() => [...lists].sort((a, b) => a.id.localeCompare(b.id)), [lists])

  const set = (patch: Partial<ListForm>) =>
    setEditing((e) => (e ? { ...e, form: { ...e.form, ...patch } } : e))

  const open = (form: ListForm, isNew: boolean) => {
    setInvalid(null)
    setEditing({ form, isNew })
  }

  const handleSave = async () => {
    if (!editing) return
    const r = listFromForm(editing.form)
    if (!r.ok) {
      setInvalid(
        r.field === "id"
          ? t("invalidId")
          : r.line
            ? t("invalidEntry", { line: r.line, value: r.value ?? "", kind: t(`kind.${editing.form.kind}`) })
            : t("tooMany", { max: MAX_ENTRIES }),
      )
      return
    }
    if (editing.isNew && lists.some((l) => l.id === r.list.id)) {
      setInvalid(t("idInUse"))
      return
    }
    setSaving(true)
    try {
      await (editing.isNew ? createList(r.list) : saveList(r.list))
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
      await deleteList(deleteId)
      toast.success(t("deleted"))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("deleteFailed"))
    } finally {
      setDeleteId(null)
    }
  }

  const copyReference = (id: string) => {
    navigator.clipboard
      .writeText(listReference(id))
      .then(() => toast.success(t("copied")))
      .catch(() => toast.error(listReference(id)))
  }

  /** Adds the entries of a text file (one a line) to the editor's. */
  const importFile = async (f: File | undefined) => {
    if (!f || !editing) return
    const text = await f.text()
    const added = parseEntries(text).length
    set({ entries: editing.form.entries.trim() ? `${editing.form.entries.trimEnd()}\n${text}` : text })
    toast.success(t("imported", { count: added }))
    if (file.current) file.current.value = ""
  }

  const row = (l: NamedList) => (
    <TableRow key={l.id}>
      <TableCell>
        <div className="font-medium">{l.name || l.id}</div>
        {l.desc && <div className="text-xs text-muted-foreground">{l.desc}</div>}
      </TableCell>
      <TableCell>
        <Badge variant="secondary">{t(`kind.${l.kind}`)}</Badge>
      </TableCell>
      <TableCell className="tabular-nums">{l.items.length}</TableCell>
      <TableCell>
        <button
          type="button"
          className="inline-flex items-center gap-1.5 rounded px-1 font-mono text-xs text-muted-foreground hover:bg-muted hover:text-foreground"
          onClick={() => copyReference(l.id)}
          title={t("copyReference")}
        >
          {listReference(l.id)}
          <Copy className="h-3 w-3" />
        </button>
      </TableCell>
      <TableCell>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="ghost" size="icon" className="h-8 w-8">
              <MoreHorizontal className="h-4 w-4" />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end">
            <DropdownMenuItem onClick={() => open(formFromList(l), false)}>
              <Pencil className="mr-2 h-4 w-4" />
              {tc("edit")}
            </DropdownMenuItem>
            <DropdownMenuItem className="text-destructive" onClick={() => setDeleteId(l.id)}>
              <Trash2 className="mr-2 h-4 w-4" />
              {tc("delete")}
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </TableCell>
    </TableRow>
  )

  const form = editing?.form
  const count = useMemo(() => (form ? parseEntries(form.entries).length : 0), [form])

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("title")}
        description={t("description")}
        icon={<ListChecks className="h-6 w-6" />}
        actions={
          <Button onClick={() => open(emptyListForm(), true)}>
            <Plus className="mr-2 h-4 w-4" />
            {t("newList")}
          </Button>
        }
      />

      <p className="max-w-3xl text-sm text-muted-foreground">{t("explanation")}</p>

      <div className="overflow-hidden rounded-xl border bg-card shadow-sm">
        <Table>
          <TableHeader>
            <TableRow className="bg-muted/50 hover:bg-muted/50">
              <TableHead>{t("name")}</TableHead>
              <TableHead>{t("kindLabel")}</TableHead>
              <TableHead>{t("entries")}</TableHead>
              <TableHead>{t("reference")}</TableHead>
              <TableHead className="w-[70px]" />
            </TableRow>
          </TableHeader>
          <TableBody>
            {loading && lists.length === 0 ? (
              Array.from({ length: 3 }).map((_, i) => (
                <TableRow key={i}>
                  {Array.from({ length: COLUMNS }).map((_, j) => (
                    <TableCell key={j}>
                      <Skeleton className="h-4 w-full" />
                    </TableCell>
                  ))}
                </TableRow>
              ))
            ) : lists.length === 0 ? (
              <TableRow>
                <TableCell colSpan={COLUMNS} className="py-12 text-center">
                  <div className="flex flex-col items-center gap-2">
                    <ListChecks className="h-8 w-8 text-muted-foreground" />
                    <p className="text-muted-foreground">{t("empty")}</p>
                    <Button variant="outline" size="sm" onClick={() => open(emptyListForm(), true)}>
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

      <Dialog open={!!editing} onOpenChange={(o) => !o && setEditing(null)}>
        <DialogContent className="max-h-[90vh] overflow-y-auto sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle>{editing?.isNew ? t("newList") : t("editList")}</DialogTitle>
            <DialogDescription>{t("editorDescription")}</DialogDescription>
          </DialogHeader>
          {form && (
            <div className="grid gap-4">
              <div className="grid gap-4 sm:grid-cols-2">
                <div className="grid gap-1.5">
                  <Label htmlFor="list-id">ID</Label>
                  <Input
                    id="list-id"
                    value={form.id}
                    disabled={!editing?.isNew}
                    placeholder="offices"
                    onChange={(e) => set({ id: e.target.value })}
                  />
                </div>
                <div className="grid gap-1.5">
                  <Label htmlFor="list-name">{t("name")}</Label>
                  <Input id="list-name" value={form.name} onChange={(e) => set({ name: e.target.value })} />
                </div>
                <div className="grid gap-1.5 sm:col-span-2">
                  <Label htmlFor="list-desc">{t("descriptionField")}</Label>
                  <Input id="list-desc" value={form.desc} onChange={(e) => set({ desc: e.target.value })} />
                </div>
                <div className="grid min-w-0 gap-1.5">
                  <Label>{t("kindLabel")}</Label>
                  <Select value={form.kind} onValueChange={(v) => set({ kind: v as ListKind })}>
                    <SelectTrigger className="w-full">
                      <SelectValue>{t(`kind.${form.kind}`)}</SelectValue>
                    </SelectTrigger>
                    <SelectContent>
                      {LIST_KINDS.map((k) => (
                        <SelectItem key={k} value={k}>
                          {t(`kindLong.${k}`)}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
              </div>
              <div className="grid gap-1.5">
                <div className="flex items-center justify-between">
                  <Label htmlFor="list-entries">
                    {t("entries")} <span className="text-muted-foreground tabular-nums">({count})</span>
                  </Label>
                  <Button variant="ghost" size="sm" onClick={() => file.current?.click()}>
                    <Upload className="mr-2 h-4 w-4" />
                    {t("importFile")}
                  </Button>
                  <input
                    ref={file}
                    type="file"
                    accept=".txt,.csv,.list,text/plain"
                    className="hidden"
                    onChange={(e) => importFile(e.target.files?.[0])}
                  />
                </div>
                <Textarea
                  id="list-entries"
                  rows={12}
                  className="font-mono text-sm"
                  placeholder={PLACEHOLDER[form.kind]}
                  value={form.entries}
                  onChange={(e) => set({ entries: e.target.value })}
                />
                <p className="text-xs text-muted-foreground">{t(`entriesHint.${form.kind}`)}</p>
              </div>
              {invalid && <p className="text-sm text-destructive">{invalid}</p>}
              {!editing?.isNew && (
                <p className="text-xs text-muted-foreground">
                  {t("useIt", { reference: listReference(form.id) })}
                </p>
              )}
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
