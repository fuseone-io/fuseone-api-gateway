// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useMemo, useRef, useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { Plus, Pencil, Trash2, MoreHorizontal, Search, Binary, Upload, Loader2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Textarea } from "@/components/ui/textarea"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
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
import { Skeleton } from "@/components/ui/skeleton"
import { PageHeader } from "@/components/page-header"
import { useProtoStore } from "@/stores/proto-store"
import {
  emptyProtoForm,
  formFromProto,
  protoContent,
  protoKind,
  protoMethods,
  protoRequest,
  type Proto,
  type ProtoForm,
} from "@/lib/protos"

export default function ProtosPage() {
  const t = useTranslations("protos")
  const tc = useTranslations("common")
  const { protos, loading, loaded, fetchProtos, deleteProto } = useProtoStore()
  // Local UI state: the search box, the open dialog and the pending removal.
  const [search, setSearch] = useState("")
  const [editing, setEditing] = useState<Proto | "new" | null>(null)
  const [deleteId, setDeleteId] = useState<string | null>(null)

  useEffect(() => {
    fetchProtos().catch((err) => toast.error(err.message))
  }, [fetchProtos])

  const filtered = useMemo(() => {
    const q = search.trim().toLowerCase()
    if (!q) return protos
    return protos.filter(
      (p) =>
        p.id.toLowerCase().includes(q) ||
        (p.desc || "").toLowerCase().includes(q) ||
        protoMethods(p.content).some((s) => s.service.toLowerCase().includes(q))
    )
  }, [protos, search])

  const handleDelete = async () => {
    if (!deleteId) return
    try {
      await deleteProto(deleteId)
      toast.success(t("deleted"))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("deleteFailed"))
    } finally {
      setDeleteId(null)
    }
  }

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("title")}
        description={t("description")}
        icon={<Binary className="h-6 w-6" />}
        actions={
          <Button onClick={() => setEditing("new")}>
            <Plus className="h-4 w-4 mr-2" />
            {t("newProto")}
          </Button>
        }
      />

      <div className="rounded-lg border bg-muted/30 px-4 py-3 text-sm text-muted-foreground">
        {t("info")}
      </div>

      <div className="relative">
        <Search className="absolute left-3 top-1/2 -translate-y-1/2 h-4 w-4 text-muted-foreground" />
        <Input
          placeholder={t("search")}
          value={search}
          onChange={(e) => setSearch(e.target.value)}
          className="pl-9"
        />
      </div>

      {loading && !loaded ? (
        <div className="space-y-3">
          {Array.from({ length: 4 }).map((_, i) => (
            <Skeleton key={i} className="h-12 w-full" />
          ))}
        </div>
      ) : filtered.length === 0 ? (
        <div className="flex flex-col items-center justify-center py-16 gap-3">
          <Binary className="h-12 w-12 text-muted-foreground/20" />
          <p className="text-sm text-muted-foreground">{search ? t("noMatch") : t("empty")}</p>
        </div>
      ) : (
        <div className="rounded-lg border">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{t("id")}</TableHead>
                <TableHead>{t("format")}</TableHead>
                <TableHead>{t("services")}</TableHead>
                <TableHead>{t("descriptionLabel")}</TableHead>
                <TableHead className="w-12" />
              </TableRow>
            </TableHeader>
            <TableBody>
              {filtered.map((p) => {
                const services = protoMethods(p.content)
                return (
                  <TableRow key={p.id} className="cursor-pointer" onClick={() => setEditing(p)}>
                    <TableCell className="font-mono text-sm">{p.id}</TableCell>
                    <TableCell>
                      <Badge variant="outline">
                        {protoKind(p.content) === "source" ? t("source") : t("descriptorSet")}
                      </Badge>
                    </TableCell>
                    <TableCell className="text-sm">
                      {services.length === 0 ? (
                        <span className="text-muted-foreground">—</span>
                      ) : (
                        <div className="flex flex-wrap gap-1">
                          {services.map((s) => (
                            <Badge key={s.service} variant="secondary" className="font-mono text-xs">
                              {s.service} ({s.methods.length})
                            </Badge>
                          ))}
                        </div>
                      )}
                    </TableCell>
                    <TableCell className="text-sm text-muted-foreground max-w-xs truncate">{p.desc || ""}</TableCell>
                    <TableCell onClick={(e) => e.stopPropagation()}>
                      <DropdownMenu>
                        <DropdownMenuTrigger asChild>
                          <Button variant="ghost" size="icon" aria-label={tc("actions")}>
                            <MoreHorizontal className="h-4 w-4" />
                          </Button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="end">
                          <DropdownMenuItem onClick={() => setEditing(p)}>
                            <Pencil className="h-4 w-4 mr-2" />
                            {tc("edit")}
                          </DropdownMenuItem>
                          <DropdownMenuItem className="text-destructive" onClick={() => setDeleteId(p.id)}>
                            <Trash2 className="h-4 w-4 mr-2" />
                            {tc("delete")}
                          </DropdownMenuItem>
                        </DropdownMenuContent>
                      </DropdownMenu>
                    </TableCell>
                  </TableRow>
                )
              })}
            </TableBody>
          </Table>
        </div>
      )}

      {editing && (
        <ProtoDialog proto={editing === "new" ? null : editing} onClose={() => setEditing(null)} />
      )}

      <AlertDialog open={!!deleteId} onOpenChange={(open) => !open && setDeleteId(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("deleteTitle")}</AlertDialogTitle>
            <AlertDialogDescription>{t("deleteDescription", { id: deleteId ?? "" })}</AlertDialogDescription>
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

function ProtoDialog({ proto, onClose }: { proto: Proto | null; onClose: () => void }) {
  const t = useTranslations("protos")
  const tc = useTranslations("common")
  const saveProto = useProtoStore((s) => s.saveProto)
  // Local form state, dropped when the dialog closes.
  const [form, setForm] = useState<ProtoForm>(proto ? formFromProto(proto) : emptyProtoForm())
  const [saving, setSaving] = useState(false)
  const fileInput = useRef<HTMLInputElement>(null)

  const kind = protoKind(form.content)
  const services = useMemo(() => protoMethods(form.content), [form.content])

  const loadFile = async (file: File) => {
    const content = protoContent(file.name, new Uint8Array(await file.arrayBuffer()))
    setForm((f) => ({
      ...f,
      content,
      id: f.id || file.name.replace(/\.[^.]*$/, "").replace(/[^A-Za-z0-9\-_.]/g, "-").slice(0, 64),
    }))
  }

  const submit = async () => {
    const req = protoRequest(form)
    if (!req.ok) {
      toast.error(t(`errors.${req.error}`))
      return
    }
    setSaving(true)
    try {
      await saveProto(req.id, req.body)
      toast.success(proto ? t("updated") : t("created"))
      onClose()
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("saveFailed"))
    } finally {
      setSaving(false)
    }
  }

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="sm:max-w-3xl">
        <DialogHeader>
          <DialogTitle>{proto ? t("editTitle", { id: proto.id }) : t("newProto")}</DialogTitle>
          <DialogDescription>{t("dialogDescription")}</DialogDescription>
        </DialogHeader>

        <div className="space-y-4">
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="space-y-2">
              <Label htmlFor="proto-id">{t("id")}</Label>
              <Input
                id="proto-id"
                value={form.id}
                disabled={!!proto}
                placeholder="hello"
                className="font-mono"
                onChange={(e) => setForm({ ...form, id: e.target.value })}
              />
            </div>
            <div className="space-y-2">
              <Label htmlFor="proto-desc">{t("descriptionLabel")}</Label>
              <Input
                id="proto-desc"
                value={form.desc}
                placeholder={t("descriptionPlaceholder")}
                onChange={(e) => setForm({ ...form, desc: e.target.value })}
              />
            </div>
          </div>

          <div className="space-y-2">
            <div className="flex items-center justify-between">
              <Label htmlFor="proto-content">
                {t("content")}{" "}
                {form.content.trim() && (
                  <Badge variant="outline" className="ml-2">
                    {kind === "source" ? t("source") : t("descriptorSet")}
                  </Badge>
                )}
              </Label>
              <Button type="button" variant="outline" size="sm" onClick={() => fileInput.current?.click()}>
                <Upload className="h-4 w-4 mr-2" />
                {t("upload")}
              </Button>
              <input
                ref={fileInput}
                type="file"
                accept=".proto,.pb,.protoset,.desc,.bin"
                className="hidden"
                onChange={(e) => {
                  const file = e.target.files?.[0]
                  if (file) loadFile(file).catch((err) => toast.error(err.message))
                  e.target.value = ""
                }}
              />
            </div>
            <Textarea
              id="proto-content"
              value={form.content}
              rows={14}
              spellCheck={false}
              className="font-mono text-xs"
              placeholder={'syntax = "proto3";\npackage helloworld;\n\nservice Greeter {\n  rpc SayHello (HelloRequest) returns (HelloReply) {}\n}'}
              onChange={(e) => setForm({ ...form, content: e.target.value })}
            />
            <p className="text-xs text-muted-foreground">{t("contentHelp")}</p>
          </div>

          {services.length > 0 && (
            <div className="rounded-lg border bg-muted/30 px-4 py-3 space-y-1">
              <p className="text-sm font-medium">{t("methodsTitle")}</p>
              {services.map((s) => (
                <p key={s.service} className="text-xs font-mono text-muted-foreground">
                  {s.service}: {s.methods.length ? s.methods.join(", ") : t("noUnary")}
                </p>
              ))}
            </div>
          )}
        </div>

        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            {tc("cancel")}
          </Button>
          <Button onClick={submit} disabled={saving}>
            {saving && <Loader2 className="h-4 w-4 mr-2 animate-spin" />}
            {tc("save")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
