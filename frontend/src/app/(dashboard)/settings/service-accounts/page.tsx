// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

// Service accounts: identities for automation that belong to no person.
// Reading them takes service_accounts:read; changing them, and the roles
// that can be given, service_accounts:write. Neither needs users:read: the
// server answers each account with its role's permissions and its creator.

import { useEffect, useRef, useState } from "react"
import { useRouter, useSearchParams } from "next/navigation"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { ArrowLeft, Plus, ServerCog } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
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
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { Skeleton } from "@/components/ui/skeleton"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import { Textarea } from "@/components/ui/textarea"
import { ApiTokenTable, IssueTokenDialog, RevokeTokenDialog, tokenMessage } from "@/components/api-tokens"
import { api, ApiError } from "@/lib/api-client"
import { holds } from "@/lib/api-tokens"
import {
  SERVICE_ACCOUNT_DESCRIPTION_MAX,
  SERVICE_ACCOUNT_DISPLAY_NAME_MAX,
  SERVICE_ACCOUNT_USERNAME_MAX,
  accountChanges,
  accountErrorKey,
  liveTokens,
  serviceTokenPermissions,
  tooLong,
} from "@/lib/service-accounts"
import { useServiceAccountStore } from "@/stores/service-account-store"
import type { ApiToken } from "@/types/api-token"
import type { User } from "@/types/auth"
import type { AssignableRole, ServiceAccount } from "@/types/service-account"

const READ = "service_accounts:read"
const WRITE = "service_accounts:write"

const when = (iso?: string) => (iso ? new Date(iso).toLocaleString() : "")

const STATUS_STYLE: Record<ServiceAccount["status"], string> = {
  active: "bg-green-500/10 text-green-600 border-green-200",
  suspended: "bg-amber-500/10 text-amber-600 border-amber-200",
  retired: "bg-muted text-muted-foreground",
}

/** The roles the caller may give: null while asked, "failed" when the server did not answer. */
type Assignable = AssignableRole[] | null | "failed"

type Translate = ReturnType<typeof useTranslations>

/** A refusal in the user's words: named by its code, else as the server says it. */
const refusal = (t: Translate, err: unknown) => {
  const key = accountErrorKey(err)
  return key ? t(key) : tokenMessage(err, t("actionFailed"))
}

export default function ServiceAccountsContent() {
  const t = useTranslations("settings.serviceAccounts")
  const accountId = useSearchParams().get("account")
  const [me, setMe] = useState<User | null>(null)
  const [meFailed, setMeFailed] = useState(false)
  const [attempt, setAttempt] = useState(0)
  const [assignable, setAssignable] = useState<Assignable>(null)

  useEffect(() => {
    let live = true
    api
      .me("account")
      .then((who) => {
        if (!live) return
        setMe(who)
        if (!holds(who.permissions ?? [], WRITE)) return
        api
          .listAssignableRoles()
          .then((roles) => live && setAssignable(roles))
          .catch(() => live && setAssignable("failed"))
      })
      .catch(() => live && setMeFailed(true))
    return () => {
      live = false
    }
  }, [attempt])

  if (meFailed) {
    return (
      <div role="alert" className="space-y-2 text-sm">
        <p>{t("loadFailed")}</p>
        <Button
          variant="outline"
          size="sm"
          onClick={() => {
            setMeFailed(false)
            setAttempt((n) => n + 1)
          }}
        >
          {t("retry")}
        </Button>
      </div>
    )
  }
  if (!me) {
    return (
      <div className="space-y-3">
        <Skeleton className="h-10 w-full" />
        <Skeleton className="h-10 w-3/4" />
      </div>
    )
  }
  const perms = me.permissions ?? []
  const canRead = holds(perms, READ)
  const canWrite = holds(perms, WRITE)
  if (!canRead && !canWrite) return <p className="text-sm">{t("notAllowed")}</p>
  // Older servers only return permissions. An explicit empty grant stays empty.
  const issuer = me.api_token_grants ?? perms
  // A draft, a dialog and the tokens belong to exactly one account.
  return canRead && accountId ? (
    <AccountDetail key={accountId} id={accountId} canWrite={canWrite} issuer={issuer} assignable={assignable} />
  ) : (
    <AccountList canRead={canRead} canWrite={canWrite} assignable={assignable} />
  )
}

/** Moves to an account, or back to the list, in the settings URL. */
function useAccountLink() {
  const router = useRouter()
  const params = useSearchParams()
  return (id: string | null) => {
    const next = new URLSearchParams(params.toString())
    next.set("tab", "service-accounts")
    if (id) next.set("account", id)
    else next.delete("account")
    router.replace(`/settings?${next.toString()}`, { scroll: false })
  }
}

function AccountList({ canRead, canWrite, assignable }: { canRead: boolean; canWrite: boolean; assignable: Assignable }) {
  const t = useTranslations("settings.serviceAccounts")
  const accounts = useServiceAccountStore((s) => s.accounts)
  const loading = useServiceAccountStore((s) => s.loading)
  const failed = useServiceAccountStore((s) => s.failed)
  const load = useServiceAccountStore((s) => s.load)
  const open = useAccountLink()
  const [creating, setCreating] = useState(false)

  useEffect(() => {
    if (canRead) void load()
  }, [canRead, load])

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0 flex-1 basis-64">
          <h3 className="text-lg font-semibold">{t("heading")}</h3>
          <p className="text-sm text-muted-foreground mt-1">{t("subtitle")}</p>
        </div>
        {canWrite && (
          <Button size="sm" onClick={() => setCreating(true)}>
            <Plus className="h-3.5 w-3.5 mr-1.5" />
            {t("newAccount")}
          </Button>
        )}
      </div>

      {!canRead ? (
        <p className="text-sm text-muted-foreground">{t("createOnly")}</p>
      ) : failed ? (
        <div role="alert" className="space-y-2 text-sm">
          <p>{t("loadFailed")}</p>
          <Button variant="outline" size="sm" onClick={() => void load()}>{t("retry")}</Button>
        </div>
      ) : loading && accounts.length === 0 ? (
        <div className="space-y-3">
          <Skeleton className="h-10 w-full" />
          <Skeleton className="h-10 w-3/4" />
        </div>
      ) : accounts.length === 0 ? (
        <div className="py-12 text-center rounded-lg border border-dashed bg-muted/30">
          <ServerCog className="h-10 w-10 text-muted-foreground/30 mx-auto mb-3" />
          <p className="text-sm font-medium">{t("empty")}</p>
        </div>
      ) : (
        <div className="rounded-lg border bg-card overflow-hidden">
          <Table>
            <TableHeader>
              <TableRow className="bg-muted/50 hover:bg-muted/50">
                <TableHead>{t("username")}</TableHead>
                <TableHead>{t("role")}</TableHead>
                <TableHead>{t("statusLabel")}</TableHead>
                <TableHead>{t("createdBy")}</TableHead>
                <TableHead>{t("createdAt")}</TableHead>
                <TableHead className="text-right" />
              </TableRow>
            </TableHeader>
            <TableBody>
              {accounts.map((a) => (
                <TableRow key={a.id}>
                  <TableCell className="max-w-xs [overflow-wrap:anywhere]">
                    <p className="font-medium font-mono text-sm">{a.username}</p>
                    {a.display_name !== a.username && (
                      <p className="text-xs text-muted-foreground">{a.display_name}</p>
                    )}
                  </TableCell>
                  <TableCell>{a.role_name}</TableCell>
                  <TableCell>
                    <Badge variant="outline" className={`text-xs ${STATUS_STYLE[a.status]}`}>
                      {t(`status.${a.status}`)}
                    </Badge>
                  </TableCell>
                  <TableCell className="text-sm">{a.created_by_username ?? "—"}</TableCell>
                  <TableCell className="text-xs text-muted-foreground whitespace-nowrap">{when(a.created_at)}</TableCell>
                  <TableCell className="text-right">
                    <Button variant="ghost" size="sm" onClick={() => open(a.id)}>
                      {t("manage")}
                    </Button>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      )}

      {creating && (
        <CreateAccountDialog
          assignable={assignable}
          onCreated={(created) => {
            setCreating(false)
            if (canRead) open(created.id)
          }}
          onClose={() => setCreating(false)}
        />
      )}
    </div>
  )
}

interface CreateAccountDialogProps {
  assignable: Assignable
  onCreated: (account: ServiceAccount) => void
  onClose: () => void
}

function CreateAccountDialog({ assignable, onCreated, onClose }: CreateAccountDialogProps) {
  const t = useTranslations("settings.serviceAccounts")
  const upsert = useServiceAccountStore((s) => s.upsert)
  const [username, setUsername] = useState("")
  const [displayName, setDisplayName] = useState("")
  const [description, setDescription] = useState("")
  const [roleId, setRoleId] = useState("")
  const [pending, setPending] = useState(false)
  const sending = useRef(false)

  const roles = Array.isArray(assignable) ? assignable : []
  const longUsername = tooLong(username, SERVICE_ACCOUNT_USERNAME_MAX)
  const longDisplayName = tooLong(displayName, SERVICE_ACCOUNT_DISPLAY_NAME_MAX)
  const longDescription = tooLong(description, SERVICE_ACCOUNT_DESCRIPTION_MAX)
  const valid =
    !!username.trim() && !!displayName.trim() && roles.some((r) => r.id === roleId) &&
    !longUsername && !longDisplayName && !longDescription

  const submit = () => {
    if (sending.current || !valid) return
    sending.current = true
    setPending(true)
    api
      .createServiceAccount({
        username: username.trim(),
        display_name: displayName.trim(),
        description: description.trim(),
        role_id: roleId,
      })
      .then((created) => {
        upsert(created)
        toast.success(t("created"))
        onCreated(created)
      })
      .catch((err) => toast.error(refusal(t, err)))
      .finally(() => {
        sending.current = false
        setPending(false)
      })
  }

  const guard = (e: Event) => {
    if (pending) e.preventDefault()
  }

  return (
    <Dialog open onOpenChange={(open) => !open && !pending && onClose()}>
      <DialogContent className="sm:max-w-lg" showCloseButton={!pending} onInteractOutside={guard} onEscapeKeyDown={guard}>
        <DialogHeader>
          <DialogTitle>{t("createTitle")}</DialogTitle>
          <DialogDescription>{t("createDescription")}</DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          <TextField
            id="service-account-username"
            label={t("username")}
            value={username}
            onChange={setUsername}
            tooLong={longUsername && t("tooLong", { max: SERVICE_ACCOUNT_USERNAME_MAX })}
            mono
          />
          <TextField
            id="service-account-display-name"
            label={t("displayName")}
            value={displayName}
            onChange={setDisplayName}
            tooLong={longDisplayName && t("tooLong", { max: SERVICE_ACCOUNT_DISPLAY_NAME_MAX })}
          />
          <TextField
            id="service-account-description"
            label={t("description")}
            value={description}
            onChange={setDescription}
            tooLong={longDescription && t("tooLong", { max: SERVICE_ACCOUNT_DESCRIPTION_MAX })}
            multiline
          />
          <RoleField id="service-account-role" roles={roles} value={roleId} onChange={setRoleId} />
          {assignable === "failed" ? (
            <p className="text-xs text-destructive">{t("loadFailed")}</p>
          ) : assignable && roles.length === 0 ? (
            <p className="text-xs text-amber-600">{t("noAssignableRoles")}</p>
          ) : null}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose} disabled={pending}>{t("cancel")}</Button>
          <Button onClick={submit} disabled={!valid || pending}>
            {pending ? t("creating") : t("create")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

interface TextFieldProps {
  id: string
  label: string
  value: string
  onChange: (value: string) => void
  /** The message when the value is too long, or false. */
  tooLong: string | false
  multiline?: boolean
  mono?: boolean
}

function TextField({ id, label, value, onChange, tooLong: message, multiline, mono }: TextFieldProps) {
  const props = {
    id,
    value,
    "aria-invalid": !!message,
    "aria-describedby": message ? `${id}-error` : undefined,
    onChange: (e: { target: { value: string } }) => onChange(e.target.value),
  }
  return (
    <div className="space-y-1.5">
      <Label htmlFor={id}>{label}</Label>
      {multiline ? <Textarea rows={2} {...props} /> : <Input className={mono ? "font-mono" : undefined} {...props} />}
      {message && <p id={`${id}-error`} className="text-xs text-destructive">{message}</p>}
    </div>
  )
}

interface RoleFieldProps {
  id: string
  roles: readonly { id: string; name: string }[]
  value: string
  onChange: (value: string) => void
}

function RoleField({ id, roles, value, onChange }: RoleFieldProps) {
  const t = useTranslations("settings.serviceAccounts")
  return (
    <div className="space-y-1.5">
      <Label htmlFor={id}>{t("role")}</Label>
      <Select value={value} onValueChange={onChange} disabled={roles.length === 0}>
        <SelectTrigger id={id} className="w-full sm:w-64">
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {roles.map((r) => (
            <SelectItem key={r.id} value={r.id}>{r.name}</SelectItem>
          ))}
        </SelectContent>
      </Select>
    </div>
  )
}

interface AccountDetailProps {
  id: string
  canWrite: boolean
  /** What the caller's session and role let a token be given. */
  issuer: readonly string[]
  assignable: Assignable
}

type Confirming = "suspend" | "reactivate" | "retire" | null

function AccountDetail({ id, canWrite, issuer, assignable }: AccountDetailProps) {
  const t = useTranslations("settings.serviceAccounts")
  const tt = useTranslations("settings.apiTokens")
  const upsert = useServiceAccountStore((s) => s.upsert)
  const heldFor = useServiceAccountStore((s) => s.accountId)
  const heldTokens = useServiceAccountStore((s) => s.tokens)
  const tokensLoading = useServiceAccountStore((s) => s.tokensLoading)
  const tokensFailed = useServiceAccountStore((s) => s.tokensFailed)
  const loadTokens = useServiceAccountStore((s) => s.loadTokens)
  const issued = useServiceAccountStore((s) => s.issued)
  const revokeToken = useServiceAccountStore((s) => s.revokeToken)
  const back = useAccountLink()
  const [account, setAccount] = useState<ServiceAccount | null>(null)
  const [state, setState] = useState<"loading" | "ready" | "missing" | "failed">("loading")
  const [attempt, setAttempt] = useState(0)
  const [displayName, setDisplayName] = useState("")
  const [description, setDescription] = useState("")
  const [roleId, setRoleId] = useState("")
  const [saving, setSaving] = useState(false)
  const [confirming, setConfirming] = useState<Confirming>(null)
  const [acting, setActing] = useState(false)
  const [issuing, setIssuing] = useState(false)
  const [revoking, setRevoking] = useState<ApiToken | null>(null)
  const busy = useRef(false)

  // The tokens held are this account's only once asked for it.
  const tokens = heldFor === id ? heldTokens : []

  const adopt = (a: ServiceAccount) => {
    setAccount(a)
    setDisplayName(a.display_name)
    setDescription(a.description)
    setRoleId(a.role_id)
  }

  // The console also serves a literal /roles route at this level.
  const reserved = id === "roles" || id === "." || id === ".."
  useEffect(() => {
    if (reserved) return
    let live = true
    api
      .getServiceAccount(id)
      .then((a) => {
        if (!live) return
        if (!a?.id) {
          setState("missing")
          return
        }
        adopt(a)
        setState("ready")
      })
      .catch((err) => live && setState(err instanceof ApiError && err.status === 404 ? "missing" : "failed"))
    void loadTokens(id)
    return () => {
      live = false
    }
  }, [id, attempt, loadTokens, reserved])

  const backLink = (
    <Button variant="link" size="sm" className="px-0 h-auto text-xs" onClick={() => back(null)}>
      <ArrowLeft className="h-3 w-3 mr-1" />
      {t("back")}
    </Button>
  )

  if (reserved || state === "missing") {
    return <div className="space-y-2">{backLink}<p className="text-sm">{t("notFound")}</p></div>
  }
  if (state === "failed") {
    return (
      <div className="space-y-2">
        {backLink}
        <div role="alert" className="space-y-2 text-sm">
          <p>{t("loadFailed")}</p>
          <Button
            variant="outline"
            size="sm"
            onClick={() => {
              setState("loading")
              setAttempt((n) => n + 1)
            }}
          >
            {t("retry")}
          </Button>
        </div>
      </div>
    )
  }
  if (!account) {
    return (
      <div className="space-y-3">
        <Skeleton className="h-10 w-full" />
        <Skeleton className="h-10 w-3/4" />
      </div>
    )
  }

  const retired = account.status === "retired"
  const suspended = account.status === "suspended"
  const editable = canWrite && !retired
  const roles = Array.isArray(assignable) ? assignable : []
  // The current role stays offered even when the caller could not give it,
  // and is said to be beyond them only once the roles they can give are known.
  const offered = roles.some((r) => r.id === account.role_id)
  const outsideReach = editable && Array.isArray(assignable) && !offered
  const roleOptions = offered ? roles : [{ id: account.role_id, name: account.role_name }, ...roles]
  const longDisplayName = tooLong(displayName, SERVICE_ACCOUNT_DISPLAY_NAME_MAX)
  const longDescription = tooLong(description, SERVICE_ACCOUNT_DESCRIPTION_MAX)
  const changes = accountChanges(account, { display_name: displayName, description, role_id: roleId })
  const canSave = !!changes && !!displayName.trim() && !longDisplayName && !longDescription && !saving
  const live = liveTokens(tokens)

  const save = () => {
    if (busy.current || !changes || !canSave) return
    busy.current = true
    setSaving(true)
    api
      .updateServiceAccount(account.id, changes)
      .then((a) => {
        adopt(a)
        upsert(a)
        toast.success(t("saved"))
      })
      .catch((err) => toast.error(refusal(t, err)))
      .finally(() => {
        busy.current = false
        setSaving(false)
      })
  }

  const act = (what: Exclude<Confirming, null>) => {
    if (busy.current || (what === "retire" && live > 0)) return
    busy.current = true
    setActing(true)
    const request =
      what === "retire"
        ? api.retireServiceAccount(account.id)
        : api.updateServiceAccount(account.id, { status: what === "suspend" ? "suspended" : "active" })
    request
      .then((a) => {
        // The response can include another manager's edits. Preserve only
        // fields we actually drafted, or a later PATCH would undo those edits.
        setAccount(a)
        if (changes?.display_name === undefined) setDisplayName(a.display_name)
        if (changes?.description === undefined) setDescription(a.description)
        if (changes?.role_id === undefined) setRoleId(a.role_id)
        upsert(a)
        toast.success(t(what === "suspend" ? "suspendedToast" : what === "reactivate" ? "reactivatedToast" : "retiredToast"))
      })
      .catch((err) => {
        toast.error(refusal(t, err))
        if (err instanceof ApiError && err.code === "TOKENS_ACTIVE" && useServiceAccountStore.getState().accountId === id) {
          void loadTokens(id)
        }
      })
      .finally(() => {
        busy.current = false
        setActing(false)
        setConfirming(null)
      })
  }

  return (
    <div className="space-y-6">
      <div className="space-y-1">
        {backLink}
        <div className="flex flex-wrap items-center gap-2 [overflow-wrap:anywhere]">
          <h3 className="text-lg font-semibold">{account.display_name}</h3>
          <Badge variant="outline" className={`text-xs ${STATUS_STYLE[account.status]}`}>
            {t(`status.${account.status}`)}
          </Badge>
        </div>
        <p className="text-sm text-muted-foreground font-mono [overflow-wrap:anywhere]">{account.username}</p>
        <p className="text-xs text-muted-foreground">
          {t("createdBy")}: {account.created_by_username ?? "—"} · {t("createdAt")}: {when(account.created_at)}
        </p>
      </div>

      {suspended && <p className="text-sm text-amber-600">{t("suspendedNote")}</p>}
      {retired && (
        <div className="text-sm space-y-1">
          <p>{t("retiredNote")}</p>
          {account.retired_at && (
            <p className="text-xs text-muted-foreground">{t("retiredOn", { date: when(account.retired_at) })}</p>
          )}
        </div>
      )}

      {editable ? (
        <fieldset disabled={saving || acting} className="min-w-0 rounded-lg border p-4 space-y-4">
          <TextField
            id="service-account-display-name"
            label={t("displayName")}
            value={displayName}
            onChange={setDisplayName}
            tooLong={longDisplayName && t("tooLong", { max: SERVICE_ACCOUNT_DISPLAY_NAME_MAX })}
          />
          <TextField
            id="service-account-description"
            label={t("description")}
            value={description}
            onChange={setDescription}
            tooLong={longDescription && t("tooLong", { max: SERVICE_ACCOUNT_DESCRIPTION_MAX })}
            multiline
          />
          <RoleField id="service-account-role" roles={roleOptions} value={roleId} onChange={setRoleId} />
          {outsideReach && <p className="text-xs text-muted-foreground">{t("roleOutsideReach")}</p>}
          {assignable === "failed" && <p className="text-xs text-destructive">{t("loadFailed")}</p>}
          <div className="flex flex-wrap gap-2">
            <Button size="sm" onClick={save} disabled={!canSave}>
              {saving ? t("saving") : t("save")}
            </Button>
            {suspended ? (
              <Button size="sm" variant="outline" onClick={() => setConfirming("reactivate")}>{t("reactivate")}</Button>
            ) : (
              <Button size="sm" variant="outline" onClick={() => setConfirming("suspend")}>{t("suspend")}</Button>
            )}
            <Button
              size="sm"
              variant="outline"
              className="text-destructive"
              disabled={live > 0}
              onClick={() => setConfirming("retire")}
            >
              {t("retire")}
            </Button>
          </div>
          {live > 0 && <p className="text-xs text-muted-foreground">{t("revokeTokensFirst", { count: live })}</p>}
        </fieldset>
      ) : (
        <dl className="rounded-lg border p-4 grid gap-2 text-sm sm:grid-cols-[auto_1fr] [overflow-wrap:anywhere]">
          <dt className="text-muted-foreground">{t("description")}</dt>
          <dd>{account.description || "—"}</dd>
          <dt className="text-muted-foreground">{t("role")}</dt>
          <dd>{account.role_name}</dd>
        </dl>
      )}

      <div className="space-y-3">
        <div className="flex flex-wrap items-start justify-between gap-4">
          <div className="min-w-0 flex-1 basis-64">
            <h4 className="text-base font-semibold">{t("tokens")}</h4>
            <p className="text-xs text-muted-foreground mt-1">{t("tokensNote")}</p>
          </div>
          {editable && !suspended && (
            <Button size="sm" disabled={saving || acting} onClick={() => setIssuing(true)}>
              <Plus className="h-3.5 w-3.5 mr-1.5" />
              {t("newToken")}
            </Button>
          )}
        </div>
        {tokensFailed && heldFor === id ? (
          <div role="alert" className="space-y-2 text-sm">
            <p>{t("loadFailed")}</p>
            <Button variant="outline" size="sm" onClick={() => void loadTokens(id)}>{t("retry")}</Button>
          </div>
        ) : null}
        {tokens.length > 0 ? (
          <ApiTokenTable tokens={tokens} canRevoke={canWrite} onRevoke={setRevoking} />
        ) : tokensLoading ? (
          <Skeleton className="h-10 w-full" />
        ) : !tokensFailed ? (
          <p className="text-sm text-muted-foreground">{tt("empty")}</p>
        ) : null}
      </div>

      <AlertDialog open={!!confirming} onOpenChange={(open) => !open && !acting && setConfirming(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{confirming && t(`${confirming}Title`)}</AlertDialogTitle>
            <AlertDialogDescription>
              {confirming === "retire" && live > 0
                ? t("revokeTokensFirst", { count: live })
                : confirming && t(`${confirming}Note`)}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={acting}>{t("cancel")}</AlertDialogCancel>
            <AlertDialogAction
              disabled={acting || (confirming === "retire" && live > 0)}
              className={confirming === "reactivate" ? undefined : "bg-destructive text-white hover:bg-destructive/90"}
              onClick={(e) => {
                // The dialog closes once the server answers.
                e.preventDefault()
                if (confirming) act(confirming)
              }}
            >
              {confirming && t(`${confirming}Confirm`)}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {issuing && (
        <IssueTokenDialog
          description={
            <>
              {tt("createDescription")} {tt("ownerTitle", { username: account.username })}
            </>
          }
          wildcard={false}
          permissions={serviceTokenPermissions(issuer, account.role_permissions ?? [])}
          notes={<p className="text-xs text-muted-foreground">{t("serviceTokenNote")}</p>}
          issue={(request) => api.createServiceAccountToken(account.id, request)}
          failure={(err) => refusal(t, err)}
          onIssued={issued}
          onClose={() => setIssuing(false)}
        />
      )}

      <RevokeTokenDialog
        token={revoking}
        onCancel={() => setRevoking(null)}
        onConfirm={(target) => {
          setRevoking(null)
          revokeToken(account.id, target.id)
            .then(() => toast.success(tt("revoked")))
            .catch((err) => toast.error(refusal(t, err)))
        }}
      />
    </div>
  )
}
