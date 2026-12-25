// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import { useLocale, useTranslations } from "next-intl"
import { toast } from "sonner"
import { Globe2, Loader2, RefreshCw, Save, TriangleAlert } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { Skeleton } from "@/components/ui/skeleton"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"
import { useGeoipStore } from "@/stores/geoip-store"
import { geoipSettingsInput, type GeoipForm } from "@/lib/geoip"
import type { GeoipView } from "@/types/geoip"

const formOf = (v: GeoipView): GeoipForm => ({
  enabled: v.settings.enabled,
  edition: v.settings.edition,
  account_id: v.settings.account_id,
  license_key: "",
  refresh_hours: String(v.settings.refresh_hours),
})

export default function GeoipSettingsContent() {
  const t = useTranslations("settings.geoip")
  const locale = useLocale()
  const { view, loading, refreshing, fetch, save, refresh } = useGeoipStore()
  // Local, short-lived UI state: the form being edited.
  const [form, setForm] = useState<GeoipForm | null>(null)
  const [invalid, setInvalid] = useState<string | null>(null)
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    fetch().catch((err) => toast.error(err instanceof Error ? err.message : String(err)))
  }, [fetch])
  useEffect(() => {
    if (view) setForm(formOf(view))
  }, [view])

  if (!view || !form) {
    return loading ? <Skeleton className="h-64 w-full" /> : null
  }
  const set = (patch: Partial<GeoipForm>) => setForm((f) => (f ? { ...f, ...patch } : f))
  const when = (iso: string | null) => (iso ? new Date(iso).toLocaleString(locale) : t("never"))

  const handleSave = async () => {
    const r = geoipSettingsInput(form)
    if (!r.ok) {
      setInvalid(r.field)
      return
    }
    setInvalid(null)
    setSaving(true)
    try {
      await save(r.input)
      toast.success(t("saved"))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("saveFailed"))
    } finally {
      setSaving(false)
    }
  }

  const handleRefresh = async () => {
    try {
      toast.success((await refresh()) ? t("updated") : t("upToDate"))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("refreshFailed"))
    }
  }

  const db = view.database
  const s = view.settings
  return (
    <div className="space-y-6">
      <div>
        <h2 className="flex items-center gap-2 text-lg font-semibold">
          <Globe2 className="h-5 w-5" />
          {t("title")}
        </h2>
        <p className="max-w-3xl text-sm text-muted-foreground">{t("description")}</p>
      </div>

      <div className="rounded-xl border bg-card p-4 shadow-sm">
        <div className="flex flex-wrap items-start justify-between gap-4">
          <div className="space-y-1 text-sm">
            <p className="text-xs text-muted-foreground">{t("inUse")}</p>
            {db ? (
              <>
                <p className="font-medium">
                  {db.edition} <span className="text-muted-foreground">{db.version}</span>
                </p>
                <p className="text-xs text-muted-foreground">
                  {t("fetched", { when: when(db.fetched_at), size: (db.size / (1 << 20)).toFixed(1) })}
                </p>
                <p className="font-mono text-xs text-muted-foreground" title={db.sha256}>
                  sha256 {db.sha256.slice(0, 16)}…
                </p>
              </>
            ) : (
              <p className="text-muted-foreground">{t("noDatabase")}</p>
            )}
            <p className="pt-2 text-xs text-muted-foreground">{t("lastCheck", { when: when(s.last_check_at) })}</p>
            {s.last_error && (
              <p className="flex items-start gap-1 text-xs text-destructive">
                <TriangleAlert className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                {s.last_error}
              </p>
            )}
          </div>
          <Button variant="outline" onClick={handleRefresh} disabled={refreshing || !s.enabled}>
            {refreshing ? <Loader2 className="mr-2 h-4 w-4 animate-spin" /> : <RefreshCw className="mr-2 h-4 w-4" />}
            {t("updateNow")}
          </Button>
        </div>
      </div>

      {!view.sealing && (
        <p className="flex items-start gap-2 rounded-md border border-amber-500/40 bg-amber-500/10 p-3 text-sm text-amber-700 dark:text-amber-400">
          <TriangleAlert className="mt-0.5 h-4 w-4 shrink-0" />
          {t("noSealing")}
        </p>
      )}

      <div className="grid max-w-2xl gap-4">
        <div className="flex items-center gap-3">
          <Switch id="geoip-enabled" checked={form.enabled} onCheckedChange={(v) => set({ enabled: v })} />
          <Label htmlFor="geoip-enabled">{t("enabled")}</Label>
        </div>
        <div className="grid gap-4 sm:grid-cols-2">
          <div className="grid gap-1.5">
            <Label>{t("edition")}</Label>
            <Select value={form.edition} onValueChange={(v) => set({ edition: v })}>
              <SelectTrigger className="w-full">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {view.editions.map((e) => (
                  <SelectItem key={e} value={e}>
                    {e}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <p className="text-xs text-muted-foreground">{t("editionHint")}</p>
          </div>
          <div className="grid gap-1.5">
            <Label htmlFor="geoip-hours">{t("refreshHours")}</Label>
            <Input
              id="geoip-hours"
              inputMode="numeric"
              value={form.refresh_hours}
              onChange={(e) => set({ refresh_hours: e.target.value })}
            />
            {invalid === "refresh_hours" && <p className="text-xs text-destructive">{t("invalidHours")}</p>}
          </div>
          <div className="grid gap-1.5">
            <Label htmlFor="geoip-account">{t("accountId")}</Label>
            <Input
              id="geoip-account"
              inputMode="numeric"
              value={form.account_id}
              onChange={(e) => set({ account_id: e.target.value })}
            />
            {invalid === "account_id" && <p className="text-xs text-destructive">{t("invalidAccount")}</p>}
          </div>
          <div className="grid gap-1.5">
            <Label htmlFor="geoip-key" className="flex items-center gap-2">
              {t("licenseKey")}
              {s.license_key_set && <Badge variant="secondary">{t("keySet")}</Badge>}
            </Label>
            <Input
              id="geoip-key"
              type="password"
              autoComplete="off"
              disabled={!view.sealing}
              placeholder={s.license_key_set ? t("keepKey") : ""}
              value={form.license_key}
              onChange={(e) => set({ license_key: e.target.value })}
            />
          </div>
        </div>
        <p className="text-xs text-muted-foreground">{t("howItWorks")}</p>
        <div>
          <Button onClick={handleSave} disabled={saving}>
            {saving ? <Loader2 className="mr-2 h-4 w-4 animate-spin" /> : <Save className="mr-2 h-4 w-4" />}
            {t("save")}
          </Button>
        </div>
      </div>
    </div>
  )
}
