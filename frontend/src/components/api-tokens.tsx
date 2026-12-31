// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

// What a person's tokens and a service account's tokens share: their list,
// their revocation and their issuance, whose secret is shown that once.

import { useRef, useState, type ReactNode } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { Copy } from "lucide-react"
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
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import { Textarea } from "@/components/ui/textarea"
import { ApiError } from "@/lib/api-client"
import {
  API_TOKEN_DEFAULT_EXPIRY_DAYS,
  API_TOKEN_DESCRIPTION_MAX,
  API_TOKEN_EXPIRY_DAYS,
  API_TOKEN_NAME_MAX,
  expiresAt,
  permissionsByResource,
} from "@/lib/api-tokens"
import type { ApiToken, CreatedApiToken } from "@/types/api-token"

/** A refusal the server explains (4xx) in its words, any other failure in fallback. */
export const tokenMessage = (err: unknown, fallback: string) =>
  err instanceof ApiError && err.status >= 400 && err.status < 500 ? err.message : fallback

const when = (iso?: string) => (iso ? new Date(iso).toLocaleString() : "")

const STATUS_STYLE: Record<ApiToken["status"], string> = {
  active: "bg-green-500/10 text-green-600 border-green-200",
  expired: "bg-amber-500/10 text-amber-600 border-amber-200",
  revoked: "bg-red-500/10 text-red-600 border-red-200",
}

interface ApiTokenTableProps {
  tokens: readonly ApiToken[]
  /** Whether a token in force can be revoked here. */
  canRevoke: boolean
  onRevoke: (token: ApiToken) => void
}

/** Tokens by their prefix, never their secret. */
export function ApiTokenTable({ tokens, canRevoke, onRevoke }: ApiTokenTableProps) {
  const t = useTranslations("settings.apiTokens")
  return (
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
                {canRevoke && token.status === "active" && (
                  <Button
                    variant="ghost"
                    size="sm"
                    className="text-destructive"
                    onClick={() => onRevoke(token)}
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
  )
}

interface RevokeTokenDialogProps {
  token: ApiToken | null
  onCancel: () => void
  onConfirm: (token: ApiToken) => void
}

/** Asks before a token stops working, at once and for good. */
export function RevokeTokenDialog({ token, onCancel, onConfirm }: RevokeTokenDialogProps) {
  const t = useTranslations("settings.apiTokens")
  return (
    <AlertDialog open={!!token} onOpenChange={(open) => !open && onCancel()}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{t("revokeTitle")}</AlertDialogTitle>
          <AlertDialogDescription>
            {t("revokeDescription", { name: token?.name ?? "" })}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>{t("cancel")}</AlertDialogCancel>
          <AlertDialogAction
            className="bg-destructive text-white hover:bg-destructive/90"
            onClick={() => token && onConfirm(token)}
          >
            {t("revokeConfirm")}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  )
}

/** What the issuance dialog asks for; the owner is the caller's to add. */
export interface TokenRequest {
  name: string
  description: string
  permissions: string[]
  expires_at: string
}

interface IssueTokenDialogProps {
  /** Who the token acts as, under the title. */
  description: ReactNode
  /** Whether * can be granted. */
  wildcard: boolean
  permissions: string[]
  /** Notes under the permissions. */
  notes?: ReactNode
  issue: (request: TokenRequest) => Promise<CreatedApiToken>
  /** A refusal of the issuance, in the user's words. */
  failure?: (err: unknown) => string
  onIssued: (created: CreatedApiToken) => void
  onClose: () => void
}

// The form, then the token created. The token is kept here alone, and gone
// when the dialog closes: it is never stored, listed or asked for again.
export function IssueTokenDialog({ description, wildcard, permissions, notes, issue, failure, onIssued, onClose }: IssueTokenDialogProps) {
  const t = useTranslations("settings.apiTokens")
  const [name, setName] = useState("")
  const [text, setText] = useState("")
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
  const longDescription = Array.from(text.trim()).length > API_TOKEN_DESCRIPTION_MAX
  const valid = !!name.trim() && !longName && !longDescription && chosen.length > 0

  const toggle = (perm: string) =>
    setSelected((s) => (s.includes(perm) ? s.filter((p) => p !== perm) : [...s, perm]))

  const submit = () => {
    if (sending.current || !valid) return
    sending.current = true
    setPending(true)
    issue({ name: name.trim(), description: text.trim(), permissions: chosen, expires_at: expiresAt(days) })
      .then((created) => {
        onIssued(created)
        setSecret(created.token)
      })
      .catch((err) => toast.error(failure ? failure(err) : tokenMessage(err, t("createFailed"))))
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
              <DialogDescription className="[overflow-wrap:anywhere]">{description}</DialogDescription>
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
                  value={text}
                  aria-invalid={longDescription}
                  aria-describedby={longDescription ? "api-token-description-error" : undefined}
                  rows={2}
                  onChange={(e) => setText(e.target.value)}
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
                {notes}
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
