// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import Link from "next/link"
import { useSearchParams } from "next/navigation"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { KeySquare, Plus } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { ApiTokenTable, IssueTokenDialog, RevokeTokenDialog, tokenMessage } from "@/components/api-tokens"
import { api, ApiError } from "@/lib/api-client"
import { grantablePermissions, holds } from "@/lib/api-tokens"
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
  const added = useApiTokenStore((s) => s.added)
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
        <ApiTokenTable tokens={tokens} canRevoke={canManage} onRevoke={setRevoking} />
      ) : null}

      {creating && (
        <IssueTokenDialog
          description={
            <>
              {t("createDescription")}
              {other && " " + t("ownerTitle", { username: other.user.username })}
            </>
          }
          wildcard={grantable.wildcard}
          permissions={grantable.permissions}
          notes={(grantable.wildcard || grantable.permissions.includes("users:write")) && (
            <p className="text-xs text-amber-600">{t("usersWriteNote")}</p>
          )}
          issue={(request) => api.createApiToken({ ...request, ...(other ? { owner_id: other.user.id } : {}) })}
          onIssued={added}
          onClose={() => setCreating(false)}
        />
      )}

      <RevokeTokenDialog
        token={revoking}
        onCancel={() => setRevoking(null)}
        onConfirm={(target) => {
          setRevoking(null)
          revoke(target.id)
            .then(() => toast.success(t("revoked")))
            .catch((err) => toast.error(tokenMessage(err, t("revokeFailed"))))
        }}
      />
    </div>
  )
}
