// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import {
  Plus,
  Trash2,
  MoreHorizontal,
  KeyRound,
  Search,
  Eye,
  EyeOff,
  Copy,
  Pencil,
  Server,
  CloudCog,
  Loader2,
} from "lucide-react"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Input } from "@/components/ui/input"
import { Checkbox } from "@/components/ui/checkbox"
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
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Tabs, TabsList, TabsTrigger, TabsContent } from "@/components/ui/tabs"
import { Skeleton } from "@/components/ui/skeleton"
import { PageHeader } from "@/components/page-header"
import { api, isConflict } from "@/lib/api-client"
import type { Secret, GatewaySecretManager } from "@/types/api"
import { useSecretManagerStore } from "@/stores/secret-manager-store"
import {
  managerFields,
  MANAGER_TYPE_LABELS,
  emptyManagerForm,
  isManagerType,
  formFromManager,
  managerRequest,
  referenceExample,
  WORKLOAD_IDENTITY,
  type ManagerForm,
} from "@/lib/secret-managers"

// --- Main Page ---

export default function SecretsPage() {
  const t = useTranslations("secrets")
  return (
    <div className="space-y-6">
      <PageHeader
        title={t("title")}
        description={t("description")}
        icon={<KeyRound className="h-6 w-6" />}
      />

      <Tabs defaultValue="local" className="space-y-6">
        <TabsList variant="line">
          <TabsTrigger value="local" className="gap-2">
            <KeyRound className="h-4 w-4" />
            {t("localSecrets")}
          </TabsTrigger>
          <TabsTrigger value="managers" className="gap-2">
            <CloudCog className="h-4 w-4" />
            {t("externalManagers")}
          </TabsTrigger>
        </TabsList>

        <TabsContent value="local">
          <LocalSecretsTab />
        </TabsContent>

        <TabsContent value="managers">
          <SecretManagersTab />
        </TabsContent>
      </Tabs>
    </div>
  )
}

// ============================================================================
// Local Secrets Tab
// ============================================================================

function LocalSecretsTab() {
  const t = useTranslations("secrets")
  const tc = useTranslations("common")
  const [secrets, setSecrets] = useState<Secret[]>([])
  const [loading, setLoading] = useState(true)
  const [search, setSearch] = useState("")
  const [showCreate, setShowCreate] = useState(false)
  const [editSecret, setEditSecret] = useState<Secret | null>(null)
  const [deleteId, setDeleteId] = useState<string | null>(null)

  const fetchSecrets = () => {
    setLoading(true)
    api
      .listSecrets()
      .then((res) => setSecrets(res.data || []))
      .catch((err) => toast.error(err.message))
      .finally(() => setLoading(false))
  }

  useEffect(() => {
    fetchSecrets()
  }, [])

  const filtered = secrets.filter(
    (s) =>
      !search ||
      s.name.toLowerCase().includes(search.toLowerCase()) ||
      s.description.toLowerCase().includes(search.toLowerCase())
  )

  const handleDelete = async () => {
    if (!deleteId) return
    try {
      await api.deleteSecret(deleteId)
      toast.success(t("secretDeleted"))
      fetchSecrets()
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("deleteFailed"))
    } finally {
      setDeleteId(null)
    }
  }

  return (
    <div className="space-y-4">
      {/* Toolbar */}
      <div className="flex items-center gap-3">
        <div className="relative flex-1">
          <Search className="absolute left-3 top-1/2 -translate-y-1/2 h-4 w-4 text-muted-foreground" />
          <Input
            placeholder={t("searchSecrets")}
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            className="pl-9"
          />
        </div>
        <Button onClick={() => setShowCreate(true)}>
          <Plus className="h-4 w-4 mr-2" />
          {t("newSecret")}
        </Button>
      </div>

      {/* Info banner */}
      <div className="rounded-lg border bg-muted/30 px-4 py-3 text-sm text-muted-foreground">
        <p>
          {t("localSecretsInfo")}
        </p>
      </div>

      {/* Table */}
      {loading ? (
        <div className="space-y-3">
          {Array.from({ length: 5 }).map((_, i) => (
            <Skeleton key={i} className="h-12 w-full" />
          ))}
        </div>
      ) : filtered.length === 0 ? (
        <div className="flex flex-col items-center justify-center py-16 gap-3">
          <KeyRound className="h-12 w-12 text-muted-foreground/20" />
          <p className="text-sm text-muted-foreground">
            {search ? t("noSecretsSearch") : t("noSecretsYet")}
          </p>
        </div>
      ) : (
        <div className="rounded-md border">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>{tc("name")}</TableHead>
                <TableHead>{tc("description")}</TableHead>
                <TableHead>{t("reference")}</TableHead>
                <TableHead>{t("tags")}</TableHead>
                <TableHead className="text-right">{t("created")}</TableHead>
                <TableHead className="w-[50px]" />
              </TableRow>
            </TableHeader>
            <TableBody>
              {filtered.map((secret) => (
                <TableRow key={secret.id}>
                  <TableCell className="font-medium">
                    <div className="flex items-center gap-2">
                      <KeyRound className="h-4 w-4 text-primary shrink-0" />
                      {secret.name}
                    </div>
                  </TableCell>
                  <TableCell className="text-muted-foreground max-w-[200px] truncate">
                    {secret.description || "—"}
                  </TableCell>
                  <TableCell>
                    <SecretReference name={secret.name} />
                  </TableCell>
                  <TableCell>
                    {secret.tags?.length > 0 ? (
                      <div className="flex gap-1 flex-wrap">
                        {secret.tags.map((tag) => (
                          <Badge key={tag} variant="outline" className="text-[10px]">
                            {tag}
                          </Badge>
                        ))}
                      </div>
                    ) : (
                      <span className="text-muted-foreground">—</span>
                    )}
                  </TableCell>
                  <TableCell className="text-right text-sm text-muted-foreground">
                    {new Date(secret.created_at).toLocaleDateString()}
                  </TableCell>
                  <TableCell>
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <Button variant="ghost" size="icon" className="h-8 w-8">
                          <MoreHorizontal className="h-4 w-4" />
                        </Button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end">
                        <DropdownMenuItem onClick={() => setEditSecret(secret)}>
                          <Pencil className="h-4 w-4 mr-2" />
                          Edit
                        </DropdownMenuItem>
                        <DropdownMenuItem
                          className="text-destructive"
                          onClick={() => setDeleteId(secret.id)}
                        >
                          <Trash2 className="h-4 w-4 mr-2" />
                          Delete
                        </DropdownMenuItem>
                      </DropdownMenuContent>
                    </DropdownMenu>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}

      {/* Create dialog */}
      <SecretFormDialog
        open={showCreate}
        onClose={() => setShowCreate(false)}
        onSaved={fetchSecrets}
      />

      {/* Edit dialog */}
      {editSecret && (
        <SecretFormDialog
          open
          secret={editSecret}
          onClose={() => setEditSecret(null)}
          onSaved={fetchSecrets}
        />
      )}

      {/* Delete confirmation */}
      <AlertDialog open={!!deleteId} onOpenChange={(open) => !open && setDeleteId(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("deleteSecret")}</AlertDialogTitle>
            <AlertDialogDescription>
              {t("deleteSecretConfirm")}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{tc("cancel")}</AlertDialogCancel>
            <AlertDialogAction onClick={handleDelete} className="bg-destructive text-destructive-foreground hover:bg-destructive/90">
              {tc("delete")}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}

// --- Secret reference with copy button ---

function SecretReference({ name }: { name: string }) {
  const t = useTranslations("secrets")
  const ref = `$secret://local/${name}`

  const handleCopy = () => {
    navigator.clipboard.writeText(ref)
    toast.success(t("referenceCopied"))
  }

  return (
    <button
      onClick={handleCopy}
      className="inline-flex items-center gap-1.5 rounded bg-muted px-2 py-1 font-mono text-xs hover:bg-muted/80 transition-colors"
    >
      <Copy className="h-3 w-3 text-muted-foreground" />
      {ref}
    </button>
  )
}

// --- Secret create/edit dialog ---

function SecretFormDialog({
  open,
  secret,
  onClose,
  onSaved,
}: {
  open: boolean
  secret?: Secret
  onClose: () => void
  onSaved: () => void
}) {
  const t = useTranslations("secrets")
  const tc = useTranslations("common")
  const isEdit = !!secret
  const [name, setName] = useState(secret?.name || "")
  const [description, setDescription] = useState(secret?.description || "")
  const [value, setValue] = useState("")
  const [tags, setTags] = useState(secret?.tags?.join(", ") || "")
  const [showValue, setShowValue] = useState(false)
  const [saving, setSaving] = useState(false)

  const handleSubmit = async () => {
    if (!name.trim()) {
      toast.error(t("nameRequired"))
      return
    }
    if (!isEdit && !value.trim()) {
      toast.error(t("valueRequired"))
      return
    }

    setSaving(true)
    try {
      const parsedTags = tags
        .split(",")
        .map((t) => t.trim())
        .filter(Boolean)

      if (isEdit) {
        await api.updateSecret(secret!.id, {
          description,
          value: value.trim() ? value : undefined,
          tags: parsedTags,
        })
        toast.success(t("secretUpdated"))
      } else {
        await api.createSecret({
          name: name.trim(),
          description,
          value,
          tags: parsedTags,
        })
        toast.success(t("secretCreated"))
      }
      onSaved()
      onClose()
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("saveFailed"))
    } finally {
      setSaving(false)
    }
  }

  return (
    <Dialog open={open} onOpenChange={(v) => !v && onClose()}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{isEdit ? t("editSecret") : t("newSecret")}</DialogTitle>
          <DialogDescription>
            {isEdit
              ? t("editSecretDesc")
              : t("newSecretDesc")}
          </DialogDescription>
        </DialogHeader>

        <div className="space-y-4 py-2">
          <div className="space-y-2">
            <Label>{tc("name")}</Label>
            <Input
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="my-api-key"
              disabled={isEdit}
            />
            {!isEdit && (
              <p className="text-xs text-muted-foreground">
                {t("nameHint")}
              </p>
            )}
          </div>

          <div className="space-y-2">
            <Label>{tc("description")}</Label>
            <Input
              value={description}
              onChange={(e) => setDescription(e.target.value)}
              placeholder={t("descriptionPlaceholder")}
            />
          </div>

          <div className="space-y-2">
            <Label>{isEdit ? t("newValueOptional") : t("value")}</Label>
            <div className="relative">
              <Input
                type={showValue ? "text" : "password"}
                value={value}
                onChange={(e) => setValue(e.target.value)}
                placeholder={isEdit ? t("leaveEmptyToKeep") : t("enterSecretValue")}
                className="pr-10"
              />
              <Button
                type="button"
                variant="ghost"
                size="icon"
                className="absolute right-1 top-1/2 -translate-y-1/2 h-7 w-7"
                onClick={() => setShowValue((v) => !v)}
              >
                {showValue ? (
                  <EyeOff className="h-4 w-4 text-muted-foreground" />
                ) : (
                  <Eye className="h-4 w-4 text-muted-foreground" />
                )}
              </Button>
            </div>
          </div>

          <div className="space-y-2">
            <Label>{t("tags")}</Label>
            <Input
              value={tags}
              onChange={(e) => setTags(e.target.value)}
              placeholder={t("tagsPlaceholder")}
            />
            <p className="text-xs text-muted-foreground">{t("tagsHint")}</p>
          </div>
        </div>

        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            {tc("cancel")}
          </Button>
          <Button onClick={handleSubmit} disabled={saving}>
            {saving && <Loader2 className="h-4 w-4 mr-2 animate-spin" />}
            {isEdit ? t("update") : tc("create")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// ============================================================================
// Secret Managers Tab: the gateway's secret managers
// ============================================================================

function SecretManagersTab() {
  const t = useTranslations("secrets")
  const tc = useTranslations("common")
  const { managers, loading, fetchManagers, deleteManager } = useSecretManagerStore()
  // Local UI state: the open dialog and the pending removal.
  const [editing, setEditing] = useState<GatewaySecretManager | "new" | null>(null)
  const [deleteTarget, setDeleteTarget] = useState<GatewaySecretManager | null>(null)

  useEffect(() => {
    fetchManagers().catch((err) => toast.error(err.message))
  }, [fetchManagers])

  const handleDelete = async () => {
    if (!deleteTarget) return
    try {
      await deleteManager(deleteTarget.type, deleteTarget.name)
      toast.success(t("managerRemoved"))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("deleteFailed"))
    } finally {
      setDeleteTarget(null)
    }
  }

  return (
    <div className="space-y-4">
      <div className="flex items-center justify-between gap-4">
        <p className="text-sm text-muted-foreground">{t("externalManagersInfo")}</p>
        <Button onClick={() => setEditing("new")}>
          <Plus className="h-4 w-4 mr-2" />
          {t("addManager")}
        </Button>
      </div>

      {loading && managers.length === 0 ? (
        <div className="space-y-3">
          {Array.from({ length: 3 }).map((_, i) => (
            <Skeleton key={i} className="h-20 w-full" />
          ))}
        </div>
      ) : managers.length === 0 ? (
        <div className="flex flex-col items-center justify-center py-16 gap-3">
          <CloudCog className="h-12 w-12 text-muted-foreground/20" />
          <p className="text-sm text-muted-foreground">{t("noManagersConfigured")}</p>
        </div>
      ) : (
        <div className="space-y-3">
          {managers.map((manager) => (
            <div key={manager.id} className="flex items-center gap-4 rounded-lg border p-4">
              <div className="flex h-10 w-10 items-center justify-center rounded-lg bg-primary/10 shrink-0">
                <Server className="h-5 w-5 text-primary" />
              </div>
              <div className="flex-1 min-w-0">
                <div className="flex items-center gap-2">
                  <h4 className="text-sm font-semibold">{manager.name}</h4>
                  <Badge variant="outline" className="text-[10px] uppercase">
                    {isManagerType(manager.type) ? MANAGER_TYPE_LABELS[manager.type].label : manager.type}
                  </Badge>
                  {manager.config.auth_method === WORKLOAD_IDENTITY && (
                    <Badge variant="secondary" className="text-[10px]">
                      {t("authWorkload")}
                    </Badge>
                  )}
                  {manager.desc && (
                    <span className="truncate text-xs text-muted-foreground">{manager.desc}</span>
                  )}
                </div>
                <p className="text-xs text-muted-foreground mt-0.5">
                  {t("reference")}:{" "}
                  <code className="rounded bg-muted px-1 font-mono">
                    {referenceExample(manager.type, manager.name)}
                  </code>
                </p>
              </div>
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button variant="ghost" size="icon" className="h-8 w-8">
                    <MoreHorizontal className="h-4 w-4" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  <DropdownMenuItem onClick={() => setEditing(manager)}>
                    <Pencil className="h-4 w-4 mr-2" />
                    {tc("edit")}
                  </DropdownMenuItem>
                  <DropdownMenuItem className="text-destructive" onClick={() => setDeleteTarget(manager)}>
                    <Trash2 className="h-4 w-4 mr-2" />
                    {t("remove")}
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          ))}
        </div>
      )}

      <div className="rounded-lg border bg-muted/30 px-4 py-3 text-sm text-muted-foreground">
        {t("envInfo")}
      </div>

      {editing && (
        <ManagerFormDialog
          key={editing === "new" ? "new" : editing.id}
          manager={editing === "new" ? null : editing}
          onClose={() => setEditing(null)}
        />
      )}

      <AlertDialog open={!!deleteTarget} onOpenChange={(open) => !open && setDeleteTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("removeManager")}</AlertDialogTitle>
            <AlertDialogDescription>{t("removeManagerConfirm")}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{tc("cancel")}</AlertDialogCancel>
            <AlertDialogAction
              onClick={handleDelete}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {t("remove")}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}

// --- Manager create / edit dialog ---

function ManagerFormDialog({
  manager,
  onClose,
}: {
  manager: GatewaySecretManager | null
  onClose: () => void
}) {
  const t = useTranslations("secrets")
  const tc = useTranslations("common")
  const saveManager = useSecretManagerStore((s) => s.saveManager)
  const createManager = useSecretManagerStore((s) => s.createManager)
  const managers = useSecretManagerStore((s) => s.managers)
  const [form, setForm] = useState<ManagerForm>(() =>
    manager ? formFromManager(manager) : emptyManagerForm(),
  )
  const [invalid, setInvalid] = useState<string | null>(null)
  const [saving, setSaving] = useState(false)
  const isEdit = !!manager

  const handleSubmit = async () => {
    const r = managerRequest(form)
    if (!r.ok) {
      setInvalid(r.field)
      return
    }
    // adding never replaces a manager: the server refuses it too (409)
    if (!isEdit && managers.some((m) => m.id === `${r.type}/${r.name}`)) {
      setInvalid("nameInUse")
      return
    }
    setSaving(true)
    try {
      if (isEdit) await saveManager(r.type, r.name, r.body)
      else await createManager(r.type, r.name, r.body)
      toast.success(t("managerSaved"))
      onClose()
    } catch (err) {
      if (!isEdit && isConflict(err)) setInvalid("nameInUse")
      else toast.error(err instanceof Error ? err.message : t("saveFailed"))
    } finally {
      setSaving(false)
    }
  }

  const error = (field: string) =>
    invalid === field ? <p className="text-xs text-destructive">{t("invalidField")}</p> : null
  const kept = (key: string) => form.editing?.secretsSet.includes(key)

  return (
    <Dialog open onOpenChange={(v) => !v && onClose()}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{isEdit ? t("editManager") : t("addManager")}</DialogTitle>
          <DialogDescription>{t("addManagerDesc")}</DialogDescription>
        </DialogHeader>

        <div className="space-y-4 py-2">
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="space-y-2">
              <Label>{tc("type")}</Label>
              <Select
                value={form.type}
                disabled={isEdit}
                onValueChange={(v) => isManagerType(v) && setForm({ ...form, type: v, fields: {} })}
              >
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {Object.entries(MANAGER_TYPE_LABELS).map(([key, info]) => (
                    <SelectItem key={key} value={key}>
                      {info.label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-2">
              <Label>{t("managerName")}</Label>
              <Input
                value={form.name}
                disabled={isEdit}
                onChange={(e) => setForm({ ...form, name: e.target.value })}
                placeholder="prod"
              />
              {error("name")}
              {invalid === "nameInUse" && <p className="text-xs text-destructive">{t("managerExists")}</p>}
            </div>
          </div>
          <p className="-mt-2 text-xs text-muted-foreground">
            {t("reference")}:{" "}
            <code className="font-mono">{referenceExample(form.type, form.name || "<name>")}</code>
          </p>

          <div className="space-y-2">
            <Label>{t("descriptionLabel")}</Label>
            <Input value={form.desc} onChange={(e) => setForm({ ...form, desc: e.target.value })} />
          </div>

          <div className="space-y-2">
            <Label>{t("field.auth")}</Label>
            <Select
              value={form.auth}
              onValueChange={(v) => (v === "static" || v === "workload") && setForm({ ...form, auth: v, clear: [] })}
            >
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="static">{t("authStatic")}</SelectItem>
                <SelectItem value="workload">{t("authWorkload")}</SelectItem>
              </SelectContent>
            </Select>
            {form.auth === "workload" && (
              <p className="text-xs text-muted-foreground">{t(`workloadHint.${form.type}`)}</p>
            )}
          </div>

          {managerFields(form.type, form.auth).map((field) => (
            <div key={field.key} className="space-y-2">
              <Label>
                {t(`field.${field.key}`)}
                {!field.required && <span className="text-muted-foreground"> ({t("optional")})</span>}
              </Label>
              <Input
                type={field.secret ? "password" : "text"}
                autoComplete="off"
                disabled={form.clear.includes(field.key)}
                value={form.clear.includes(field.key) ? "" : (form.fields[field.key] ?? "")}
                onChange={(e) => setForm({ ...form, fields: { ...form.fields, [field.key]: e.target.value } })}
                placeholder={kept(field.key) ? t("keptPlaceholder") : field.placeholder}
              />
              {!field.required && field.secret && kept(field.key) && (
                <label className="flex items-center gap-2 text-xs text-muted-foreground">
                  <Checkbox
                    checked={form.clear.includes(field.key)}
                    onCheckedChange={(on) =>
                      setForm({
                        ...form,
                        fields: { ...form.fields, [field.key]: "" },
                        clear: on
                          ? [...form.clear, field.key]
                          : form.clear.filter((k) => k !== field.key),
                      })
                    }
                  />
                  {t("removeCredential")}
                </label>
              )}
              {error(field.key)}
            </div>
          ))}

          {form.type === "gcp" && form.auth === "static" && (
            <div className="space-y-2">
              <Label>{t("field.gcpSource")}</Label>
              <Select
                value={form.gcpSource}
                onValueChange={(v) => (v === "account" || v === "file") && setForm({ ...form, gcpSource: v })}
              >
                <SelectTrigger>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="account">{t("gcpSourceAccount")}</SelectItem>
                  <SelectItem value="file">{t("gcpSourceFile")}</SelectItem>
                </SelectContent>
              </Select>
            </div>
          )}

          {form.type === "gcp" && form.auth === "static" && form.gcpSource === "account" && (
            <div className="space-y-2">
              <Label>{t("field.serviceAccount")}</Label>
              <Textarea
                value={form.serviceAccount}
                onChange={(e) => setForm({ ...form, serviceAccount: e.target.value })}
                placeholder={form.editing?.authConfig ? t("keptPlaceholder") : '{"type": "service_account", ...}'}
                rows={5}
                className="font-mono text-xs"
              />
              <p className="text-xs text-muted-foreground">{t("serviceAccountHint")}</p>
              {error("serviceAccount")}
            </div>
          )}

          {form.type === "gcp" && form.auth === "static" && form.gcpSource === "file" && (
            <div className="space-y-2">
              <Label>{t("field.authFile")}</Label>
              <Input
                value={form.authFile}
                onChange={(e) => setForm({ ...form, authFile: e.target.value })}
                placeholder="/etc/fuseone/gcp-sa.json"
                className="font-mono text-xs"
              />
              <p className="text-xs text-muted-foreground">
                {form.editing?.authConfig ? t("authFileReplacesHint") : t("authFileHint")}
              </p>
              {error("authFile")}
            </div>
          )}
        </div>

        <DialogFooter>
          <Button variant="outline" onClick={onClose}>
            {tc("cancel")}
          </Button>
          <Button onClick={handleSubmit} disabled={saving}>
            {saving && <Loader2 className="h-4 w-4 mr-2 animate-spin" />}
            {tc("save")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
