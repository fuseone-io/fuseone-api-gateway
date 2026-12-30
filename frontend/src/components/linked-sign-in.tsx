// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useId, useState } from "react"
import { Link2, Loader2 } from "lucide-react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { api } from "@/lib/api-client"
import { saveOAuthAttempt } from "@/lib/oauth-attempt"
import type { PublicOAuthProvider } from "@/types/oauth"

// LinkedSignIn lets the signed-in user link an identity provider to this
// account. The server asks the account's password, and its second factor
// if it has one, before the provider is contacted.
export function LinkedSignIn({ totpEnabled }: { totpEnabled: boolean }) {
  const t = useTranslations("profile")
  const passwordId = useId()
  const totpId = useId()
  const [providers, setProviders] = useState<PublicOAuthProvider[]>([])
  const [selected, setSelected] = useState<PublicOAuthProvider | null>(null)
  const [password, setPassword] = useState("")
  const [totpCode, setTotpCode] = useState("")
  const [busy, setBusy] = useState(false)

  useEffect(() => {
    api.listEnabledOAuthProviders().then(setProviders).catch(() => setProviders([]))
  }, [])

  if (providers.length === 0) return null

  const label = (p: PublicOAuthProvider) => p.display_name || p.provider

  const close = () => {
    setSelected(null)
    setPassword("")
    setTotpCode("")
  }

  const handleLink = async () => {
    if (!selected) return
    setBusy(true)
    try {
      const redirectUri = `${window.location.origin}/login/oauth/callback`
      const { url, state, binding } = await api.oauthLink(
        selected.provider, redirectUri, password, totpEnabled ? totpCode : undefined,
      )
      saveOAuthAttempt({ provider: selected.provider, state, binding })
      window.location.assign(url)
    } catch (err) {
      setPassword("")
      setTotpCode("")
      toast.error(err instanceof Error ? err.message : t("linkFailed"))
      setBusy(false)
    }
  }

  return (
    <div className="rounded-lg border bg-card p-6">
      <div className="mb-5">
        <div className="flex items-center gap-2">
          <Link2 className="h-4 w-4 text-muted-foreground" />
          <h4 className="text-sm font-semibold">{t("linkedSignIn")}</h4>
        </div>
        <p className="text-xs text-muted-foreground mt-0.5">{t("linkedSignInDescription")}</p>
      </div>

      {!selected && (
        <div className="flex flex-wrap gap-2">
          {providers.map((p) => (
            <Button key={p.provider} variant="outline" size="sm" onClick={() => setSelected(p)}>
              {t("linkProvider", { provider: label(p) })}
            </Button>
          ))}
        </div>
      )}

      {selected && (
        <div className="max-w-lg space-y-4">
          <div className="space-y-2">
            <Label htmlFor={passwordId}>{t("linkPassword")}</Label>
            <Input
              id={passwordId}
              type="password"
              autoComplete="current-password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              className="max-w-xs"
            />
          </div>
          {totpEnabled && (
            <div className="space-y-2">
              <Label htmlFor={totpId}>{t("linkTotp")}</Label>
              <Input
                id={totpId}
                inputMode="numeric"
                autoComplete="one-time-code"
                value={totpCode}
                onChange={(e) => setTotpCode(e.target.value.replace(/\D/g, "").slice(0, 6))}
                placeholder="000000"
                className="w-32 font-mono text-center tracking-widest"
                maxLength={6}
              />
            </div>
          )}
          <div className="flex items-center gap-3">
            <Button
              size="sm"
              onClick={handleLink}
              disabled={busy || !password || (totpEnabled && totpCode.length !== 6)}
            >
              {busy && <Loader2 className="h-3.5 w-3.5 mr-1.5 animate-spin" />}
              {t("linkContinue", { provider: label(selected) })}
            </Button>
            <Button variant="ghost" size="sm" onClick={close} disabled={busy}>
              {t("linkCancel")}
            </Button>
          </div>
        </div>
      )}
    </div>
  )
}
