// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useRef, useState } from "react"
import Link from "next/link"
import { useSearchParams } from "next/navigation"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { Copy, KeySquare, Plus } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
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
import { api, ApiError } from "@/lib/api-client"
import {
  API_TOKEN_DEFAULT_EXPIRY_DAYS,
  API_TOKEN_DESCRIPTION_MAX,
  API_TOKEN_EXPIRY_DAYS,
  API_TOKEN_NAME_MAX,
  expiresAt,
  grantablePermissions,
  holds,
  permissionsByResource,
} from "@/lib/api-tokens"
import { useApiTokenStore } from "@/stores/api-token-store"
import type { ApiToken } from "@/types/api-token"
import type { User } from "@/types/auth"

/** Whose tokens the page shows, once it knows. */
type Owner =
  | { kind: "loading" }
  | { kind: "self" }
  | { kind: "other"; user: User; permissions: string[] }
  | { kind: "forbidden" }
  | { kind: "missing" }
  | { kind: "failed" }

const message = (err: unknown, fallback: string) =>
  err instanceof ApiError && err.status >= 400 && err.status < 500 ? err.message : fallback

const when = (iso?: string) => (iso ? new Date(iso).toLocaleString() : "")

const STATUS_STYLE: Record<ApiToken["status"], string> = {
  active: "bg-green-500/10 text-green-600 border-green-200",
  expired: "bg-amber-500/10 text-amber-600 border-amber-200",
  revoked: "bg-red-500/10 text-red-600 border-red-200",
}

export default function ApiTokensContent() {
  const requested = useSearchParams().get("owner")
  const [attempt, setAttempt] = useState(0)
  // A draft (including the wildcard) belongs to exactly one owner.
  return (
    <OwnerTokens
      key={JSON.stringify([requested, attempt])}
      requested={requested}
      retry={() => setAttempt((n) => n + 1)}
    />
  )
}

function OwnerTokens({ requested, retry }: { requested: string | null; retry: () => void }) {
  const t = useTranslations("settings.apiTokens")
  const tokens = useApiTokenStore((s) => s.tokens)
  const loading = useApiTokenStore((s) => s.loading)
  const failed = useApiTokenStore((s) => s.failed)
  const load = useApiTokenStore((s) => s.load)
  const revoke = useApiTokenStore((s) => s.revoke)
  const [me, setMe] = useState<User | null>(null)
  const [owner, setOwner] = useState<Owner>({ kind: "loading" })
  const [creating, setCreating] = useState(false)
  const [revoking, setRevoking] = useState<ApiToken | null>(null)

  useEffect(() => {
    let live = true
    api
      .me("account")
      .then(async (who) => {
        if (!live) return
        setMe(who)
        if (!requested || requested === who.id) {
          setOwner({ kind: "self" })
          void load(null, who.id)
          return
        }
        if (!holds(who.permissions ?? [], "users:read")) {
          setOwner({ kind: "forbidden" })
          return
        }
        try {
          const [user, roles] = await Promise.all([
            api.getUser(requested, "account"),
            api.listRoles("account"),
          ])
          if (!live) return
          const role = roles.find((r) => r.id === user.role_id)
          setOwner({ kind: "other", user, permissions: role?.permissions ?? [] })
          void load(user.id)
        } catch (err) {
          if (live && err instanceof ApiError && err.status === 404) setOwner({ kind: "missing" })
          else if (live) setOwner({ kind: "failed" })
        }
      })
      .catch(() => {
        if (live) setOwner({ kind: "failed" })
      })
    return () => {
      live = false
    }
  }, [requested, load])

  const mine = me?.permissions ?? []
  const other = owner.kind === "other" ? owner : null
  // Another user's tokens are changed with users:write; the caller's own in
  // the session alone.
  const canManage = owner.kind === "self" || (!!other && holds(mine, "users:write"))
  const inactive = me?.is_active === false || other?.user.is_active === false
  // Older servers only return permissions. An explicit empty grant stays empty.
  const issuer = me?.api_token_grants ?? mine
  const canIssue = canManage && !inactive && !failed && (!other || holds(issuer, "users:write"))
  const grantable = grantablePermissions(issuer, other ? other.permissions : mine)
  const ready = owner.kind === "self" || owner.kind === "other"

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0 flex-1 basis-64 [overflow-wrap:anywhere]">
          <h3 className="text-lg font-semibold">
            {other ? t("ownerTitle", { username: other.user.username }) : t("heading")}
          </h3>
          <p className="text-sm text-muted-foreground mt-1">{t("subtitle")}</p>
          {other && (
            <Link href="/settings?tab=api-tokens" className="text-xs text-primary hover:underline">
              {t("backToMine")}
            </Link>
          )}
        </div>
        {ready && canIssue && (
          <Button size="sm" onClick={() => setCreating(true)}>
            <Plus className="h-3.5 w-3.5 mr-1.5" />
            {t("newToken")}
          </Button>
        )}
      </div>

      <div className="rounded-lg border bg-muted/30 p-4 space-y-1.5 text-xs text-muted-foreground">
        <p>{t("statusNote")}</p>
        <p>{t("dedicatedUserNote")}</p>
        <p>{t("passwordResetNote")}</p>
        <p>{t("lastUsedNote")}</p>
        <p>{t("auditNote")}</p>
      </div>

      {owner.kind === "forbidden" && <p className="text-sm">{t("ownerNotAllowed")}</p>}
      {owner.kind === "missing" && <p className="text-sm">{t("ownerNotFound")}</p>}
      {ready && inactive && (
        <p className="text-sm text-amber-600">{t("ownerInactive")}</p>
      )}

      {owner.kind === "failed" || (ready && failed) ? (
        <div role="alert" className="space-y-2 text-sm">
          <p>{t("loadFailed")}</p>
          <Button variant="outline" size="sm" onClick={retry}>{t("retry")}</Button>
        </div>
      ) : owner.kind === "loading" || (ready && loading && tokens.length === 0) ? (
        <div className="space-y-3">
          <Skeleton className="h-10 w-full" />
          <Skeleton className="h-10 w-3/4" />
        </div>
      ) : ready && tokens.length === 0 ? (
        <div className="py-12 text-center rounded-lg border border-dashed bg-muted/30">
          <KeySquare className="h-10 w-10 text-muted-foreground/30 mx-auto mb-3" />
          <p className="text-sm font-medium">{t("empty")}</p>
        </div>
      ) : ready ? (
        <div className="rounded-lg border bg-card overflow-hidden">
          <Table>
            <TableHeader>
              <TableRow className="bg-muted/50 hover:bg-muted/50">
                <TableHead>{t("name")}</TableHead>
                <TableHead>{t("prefix")}</TableHead>
                <TableHead>{t("permissions")}</TableHead>
                <TableHead>{t("statusLabel")}</TableHead>
                <TableHead>{t("expires")}</TableHead>
                <TableHead>{t("lastUsed")}</TableHead>
                <TableHead className="text-right" />
              </TableRow>
            </TableHeader>
            <TableBody>
              {tokens.map((token) => (
                <TableRow key={token.id}>
                  <TableCell>
                    <p className="font-medium">{token.name}</p>
                    {token.description && (
                      <p className="text-xs text-muted-foreground">{token.description}</p>
                    )}
                  </TableCell>
                  <TableCell className="font-mono text-xs">{`${token.prefix}…`}</TableCell>
                  <TableCell>
                    <div className="flex flex-wrap gap-1 max-w-xs" title={token.permissions.join(", ")}>
                      {token.permissions.slice(0, 3).map((p) => (
                        <Badge key={p} variant="outline" className="font-mono text-[10px]">{p}</Badge>
                      ))}
                      {token.permissions.length > 3 && (
                        <Badge variant="outline" className="text-[10px]">
                          {t("morePermissions", { count: token.permissions.length - 3 })}
                        </Badge>
                      )}
                    </div>
                  </TableCell>
                  <TableCell>
                    <Badge variant="outline" className={`text-xs ${STATUS_STYLE[token.status]}`}>
                      {t(`status.${token.status}`)}
                    </Badge>
                  </TableCell>
                  <TableCell className="text-xs text-muted-foreground whitespace-nowrap">
                    {when(token.expires_at)}
                  </TableCell>
                  <TableCell className="text-xs text-muted-foreground">
                    {token.last_used_at ? (
                      <>
                        <p className="whitespace-nowrap">{when(token.last_used_at)}</p>
                        {token.last_used_ip && <p className="font-mono">{token.last_used_ip}</p>}
                      </>
                    ) : (
                      t("neverUsed")
                    )}
                  </TableCell>
                  <TableCell className="text-right">
                    {canManage && token.status === "active" && (
                      <Button
                        variant="ghost"
                        size="sm"
                        className="text-destructive"
                        onClick={() => setRevoking(token)}
                      >
                        {t("revoke")}
                      </Button>
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        </div>
      ) : null}

      {creating && (
        <CreateTokenDialog
          ownerId={other?.user.id}
          otherName={other?.user.username}
          wildcard={grantable.wildcard}
          permissions={grantable.permissions}
          onClose={() => setCreating(false)}
        />
      )}

      <AlertDialog open={!!revoking} onOpenChange={(open) => !open && setRevoking(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("revokeTitle")}</AlertDialogTitle>
            <AlertDialogDescription>
              {t("revokeDescription", { name: revoking?.name ?? "" })}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{t("cancel")}</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white hover:bg-destructive/90"
              onClick={() => {
                const target = revoking
                setRevoking(null)
                if (!target) return
                revoke(target.id)
                  .then(() => toast.success(t("revoked")))
                  .catch((err) => toast.error(message(err, t("revokeFailed"))))
              }}
            >
              {t("revokeConfirm")}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}

interface CreateTokenDialogProps {
  /** Another user's id; the caller's own token when left out. */
  ownerId?: string
  otherName?: string
  wildcard: boolean
  permissions: string[]
  onClose: () => void
}

// The form, then the token created. The token is kept here alone, and gone
// when the dialog closes: it is never stored, listed or asked for again.
function CreateTokenDialog({ ownerId, otherName, wildcard, permissions, onClose }: CreateTokenDialogProps) {
  const t = useTranslations("settings.apiTokens")
  const added = useApiTokenStore((s) => s.added)
  const [name, setName] = useState("")
  const [description, setDescription] = useState("")
  const [days, setDays] = useState(API_TOKEN_DEFAULT_EXPIRY_DAYS)
  const [selected, setSelected] = useState<string[]>([])
  const [pending, setPending] = useState(false)
  const [secret, setSecret] = useState<string | null>(null)
  // A second click before the first renders is not a second request.
  const sending = useRef(false)

  const all = selected.includes("*")
  const chosen = all ? ["*"] : selected
  // The API trims and counts Unicode code points. Native maxlength uses UTF-16 units.
  const longName = Array.from(name.trim()).length > API_TOKEN_NAME_MAX
  const longDescription = Array.from(description.trim()).length > API_TOKEN_DESCRIPTION_MAX
  const valid = !!name.trim() && !longName && !longDescription && chosen.length > 0

  const toggle = (perm: string) =>
    setSelected((s) => (s.includes(perm) ? s.filter((p) => p !== perm) : [...s, perm]))

  const submit = () => {
    if (sending.current || !valid) return
    sending.current = true
    setPending(true)
    api
      .createApiToken({
        name: name.trim(),
        description: description.trim(),
        permissions: chosen,
        expires_at: expiresAt(days),
        ...(ownerId ? { owner_id: ownerId } : {}),
      })
      .then((created) => {
        added(created)
        setSecret(created.token)
      })
      .catch((err) => toast.error(message(err, t("createFailed"))))
      .finally(() => {
        sending.current = false
        setPending(false)
      })
  }

  const copy = async () => {
    if (!secret) return
    try {
      await navigator.clipboard.writeText(secret)
      toast.success(t("copied"))
    } catch {
      toast.error(t("copyFailed"))
    }
  }

  // Nothing closes the dialog while the creation is in flight, nor once
  // the token shows but by its button: the token is not shown again.
  const close = () => {
    if (pending) return
    setSecret(null)
    onClose()
  }
  const guard = (e: Event) => {
    if (pending || secret) e.preventDefault()
  }

  return (
    <Dialog open onOpenChange={(open) => !open && close()}>
      <DialogContent
        className="sm:max-w-lg"
        showCloseButton={!pending && !secret}
        onInteractOutside={guard}
        onEscapeKeyDown={guard}
      >
        {secret ? (
          <>
            <DialogHeader>
              <DialogTitle>{t("createdTitle")}</DialogTitle>
              <DialogDescription>{t("secretOnce")}</DialogDescription>
            </DialogHeader>
            <div className="flex gap-2">
              <Input
                readOnly
                value={secret}
                aria-label={t("tokenLabel")}
                autoComplete="off"
                spellCheck={false}
                className="font-mono text-xs"
                onFocus={(e) => e.currentTarget.select()}
              />
              <Button variant="outline" size="sm" onClick={copy}>
                <Copy className="h-3.5 w-3.5 mr-1.5" />
                {t("copy")}
              </Button>
            </div>
            <DialogFooter>
              <Button onClick={close}>{t("done")}</Button>
            </DialogFooter>
          </>
        ) : (
          <>
            <DialogHeader>
              <DialogTitle>{t("newToken")}</DialogTitle>
              <DialogDescription className="[overflow-wrap:anywhere]">
                {t("createDescription")}
                {otherName && " " + t("ownerTitle", { username: otherName })}
              </DialogDescription>
            </DialogHeader>
            <div className="space-y-4 max-h-[60vh] overflow-y-auto pr-1">
              <div className="space-y-1.5">
                <Label htmlFor="api-token-name">{t("name")}</Label>
                <Input
                  id="api-token-name"
                  value={name}
                  aria-invalid={longName}
                  aria-describedby={longName ? "api-token-name-error" : undefined}
                  onChange={(e) => setName(e.target.value)}
                />
                {longName && (
                  <p id="api-token-name-error" className="text-xs text-destructive">
                    {t("tooLong", { max: API_TOKEN_NAME_MAX })}
                  </p>
                )}
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="api-token-description">{t("description")}</Label>
                <Textarea
                  id="api-token-description"
                  value={description}
                  aria-invalid={longDescription}
                  aria-describedby={longDescription ? "api-token-description-error" : undefined}
                  rows={2}
                  onChange={(e) => setDescription(e.target.value)}
                />
                {longDescription && (
                  <p id="api-token-description-error" className="text-xs text-destructive">
                    {t("tooLong", { max: API_TOKEN_DESCRIPTION_MAX })}
                  </p>
                )}
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="api-token-expiry">{t("expiry")}</Label>
                <Select value={String(days)} onValueChange={(v) => setDays(Number(v))}>
                  <SelectTrigger id="api-token-expiry" className="w-48">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {API_TOKEN_EXPIRY_DAYS.map((d) => (
                      <SelectItem key={d} value={String(d)}>
                        {t("expiryDays", { days: d })}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
              <div className="space-y-2">
                <p className="text-sm font-medium">{t("permissions")}</p>
                <p className="text-xs text-muted-foreground">{t("permissionsNote")}</p>
                {wildcard && (
                  <div className="space-y-1 rounded-md border p-3">
                    <div className="flex items-center gap-2">
                      <Checkbox id="api-token-perm-*" checked={all} onCheckedChange={() => toggle("*")} />
                      <label htmlFor="api-token-perm-*" className="text-sm font-medium cursor-pointer">
                        {t("wildcard")} (*)
                      </label>
                    </div>
                    <p className="text-xs text-muted-foreground">{t("wildcardNote")}</p>
                  </div>
                )}
                {permissions.length === 0 && !wildcard && (
                  <p className="text-xs">{t("nothingToGrant")}</p>
                )}
                {permissionsByResource(permissions).map(([resource, perms]) => (
                  <div key={resource} className="flex flex-wrap items-center gap-x-4 gap-y-1">
                    {perms.map((perm) => (
                      <div key={perm} className="flex items-center gap-1.5">
                        <Checkbox
                          id={`api-token-perm-${perm}`}
                          checked={all || selected.includes(perm)}
                          disabled={all}
                          onCheckedChange={() => toggle(perm)}
                        />
                        <label
                          htmlFor={`api-token-perm-${perm}`}
                          className="font-mono text-xs cursor-pointer"
                        >
                          {perm}
                        </label>
                      </div>
                    ))}
                  </div>
                ))}
                {(wildcard || permissions.includes("users:write")) && (
                  <p className="text-xs text-amber-600">{t("usersWriteNote")}</p>
                )}
              </div>
            </div>
            <DialogFooter>
              <Button variant="outline" onClick={close} disabled={pending}>
                {t("cancel")}
              </Button>
              <Button onClick={submit} disabled={!valid || pending}>
                {pending ? t("creating") : t("create")}
              </Button>
            </DialogFooter>
          </>
        )}
      </DialogContent>
    </Dialog>
  )
}
