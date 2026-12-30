// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import { toast } from "sonner"
import { useTranslations } from "next-intl"
import { X } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Checkbox } from "@/components/ui/checkbox"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { api } from "@/lib/api-client"
import { planChoices } from "@/lib/portal"
import type { APISIXConsumerGroup } from "@/types/apisix"

interface PortalSettingsDialogProps {
  apiId: string
  open: boolean
  onOpenChange: (open: boolean) => void
}

// PortalSettingsDialog edits how an API shows on the developer portal: its
// visibility, categories, OpenAPI document, and the plans developers can
// subscribe with (consumer groups, in the order offered). Settings it could
// not read are never saved, since saving writes every field.
export function PortalSettingsDialog({ apiId, open, onOpenChange }: PortalSettingsDialogProps) {
  const t = useTranslations("apis.detail.editor")
  const tc = useTranslations("common")
  const [loaded, setLoaded] = useState(false)
  const [loadFailed, setLoadFailed] = useState(false)
  const [visible, setVisible] = useState(false)
  const [categories, setCategories] = useState<string[]>([])
  const [spec, setSpec] = useState("")
  const [plans, setPlans] = useState<string[]>([])
  const [groups, setGroups] = useState<APISIXConsumerGroup[]>([])
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    if (!open) return
    let cancelled = false
    setLoaded(false)
    setLoadFailed(false)
    Promise.all([api.getPortalSettings(apiId), api.listResource("consumer-groups")])
      .then(([settings, available]) => {
        if (cancelled) return
        setVisible(settings.portal_visible)
        setCategories(settings.portal_categories || [])
        setSpec(settings.openapi_spec || "")
        setPlans(settings.plans || [])
        setGroups((available?.list || []).map((n) => n.value as APISIXConsumerGroup))
        setLoaded(true)
      })
      .catch(() => {
        if (!cancelled) setLoadFailed(true)
      })
    return () => {
      cancelled = true
    }
  }, [apiId, open])

  const togglePlan = (id: string, offered: boolean) =>
    setPlans((current) => (offered ? [...current.filter((p) => p !== id), id] : current.filter((p) => p !== id)))

  const handleSpecFile = (e: React.ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0]
    if (!file) return
    const reader = new FileReader()
    reader.onload = (ev) => {
      setSpec(ev.target?.result as string)
      toast.success(t("toasts.loadedFile", { name: file.name }))
    }
    reader.readAsText(file)
  }

  const handleSave = async () => {
    if (!loaded) return
    setSaving(true)
    try {
      await api.updatePortalSettings(apiId, {
        portal_visible: visible,
        portal_categories: categories,
        openapi_spec: spec,
        plans,
      })
      toast.success(t("toasts.portalUpdated"))
      onOpenChange(false)
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("toasts.failedPortal"))
    } finally {
      setSaving(false)
    }
  }

  const choices = planChoices(groups, plans)

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[calc(100dvh-2rem)] grid-cols-1 grid-rows-[auto_minmax(0,1fr)_auto] sm:max-w-lg">
        <DialogHeader className="pr-7">
          <DialogTitle>{t("portalTitle")}</DialogTitle>
          <DialogDescription>{t("portalDescription")}</DialogDescription>
        </DialogHeader>
        {loadFailed ? (
          <p role="alert" className="rounded-md border border-destructive/40 bg-destructive/10 p-3 text-sm text-destructive">
            {t("portalLoadFailed")}
          </p>
        ) : (
          <div className="min-h-0 space-y-5 overflow-y-auto overscroll-contain px-1 py-2">
            <div className="flex items-center justify-between rounded-lg border p-3">
              <div>
                <Label htmlFor="portal-visible">{t("portalVisible")}</Label>
                <p className="text-xs text-muted-foreground mt-0.5">{t("portalVisibleDescription")}</p>
              </div>
              <Switch id="portal-visible" checked={visible} onCheckedChange={setVisible} disabled={!loaded} />
            </div>

            <div className="space-y-2">
              <Label>{t("offeredPlans")}</Label>
              <p className="text-xs text-muted-foreground">{t("offeredPlansDescription")}</p>
              {loaded && choices.length === 0 ? (
                <p className="text-sm text-muted-foreground">{t("noPlansToOffer")}</p>
              ) : (
                <div className="space-y-1.5">
                  {choices.map((choice) => (
                    <label key={choice.id} className="flex items-center gap-2 rounded-md border px-3 py-2 text-sm [overflow-wrap:anywhere]">
                      <Checkbox
                        checked={choice.offered}
                        onCheckedChange={(checked) => togglePlan(choice.id, checked === true)}
                        aria-label={choice.label}
                      />
                      <span className="font-medium">{choice.label}</span>
                      {choice.label !== choice.id && (
                        <span className="font-mono text-xs text-muted-foreground">{choice.id}</span>
                      )}
                      <span className="ml-auto flex items-center gap-2">
                        {choice.missing && <span className="text-xs text-amber-600">{t("planMissingHere")}</span>}
                        {choice.position > 0 && (
                          <Badge variant="secondary" className="text-[10px]">
                            {choice.position}
                          </Badge>
                        )}
                      </span>
                    </label>
                  ))}
                </div>
              )}
            </div>

            <div className="space-y-2">
              <Label>{t("portalCategories")}</Label>
              <div className="flex flex-wrap gap-1.5 items-center">
                {categories.map((cat, i) => (
                  <Badge key={cat} variant="secondary" className="h-auto max-w-full gap-1 whitespace-normal pl-2 pr-1 text-xs [overflow-wrap:anywhere]">
                    {cat}
                    <button
                      type="button"
                      aria-label={tc("delete")}
                      className="ml-0.5 hover:text-destructive transition-colors"
                      onClick={() => setCategories(categories.filter((_, idx) => idx !== i))}
                    >
                      <X className="h-3 w-3" />
                    </button>
                  </Badge>
                ))}
                <Input
                  placeholder={t("addCategory")}
                  className="h-8 w-40 text-sm"
                  disabled={!loaded}
                  onKeyDown={(e) => {
                    if (e.key !== "Enter") return
                    e.preventDefault()
                    const input = e.target as HTMLInputElement
                    const val = input.value.trim()
                    if (val && !categories.includes(val)) setCategories([...categories, val])
                    input.value = ""
                  }}
                />
              </div>
              <p className="text-xs text-muted-foreground">{t("categoriesDescription")}</p>
            </div>

            <div className="space-y-2">
              <div className="flex items-center justify-between">
                <Label htmlFor="portal-spec">{t("openApiSpec")}</Label>
                <label className="cursor-pointer text-xs text-primary hover:underline">
                  {t("uploadFile")}
                  <input type="file" accept=".json,.yaml,.yml" className="hidden" onChange={handleSpecFile} disabled={!loaded} />
                </label>
              </div>
              <textarea
                id="portal-spec"
                value={spec}
                onChange={(e) => setSpec(e.target.value)}
                rows={8}
                disabled={!loaded}
                className="w-full rounded-md border bg-muted p-3 font-mono text-xs focus:outline-none focus:ring-2 focus:ring-ring"
                placeholder={t("specPlaceholder")}
              />
              <p className="text-xs text-muted-foreground">{t("specDescription")}</p>
            </div>
          </div>
        )}
        <DialogFooter>
          <Button variant="outline" onClick={() => onOpenChange(false)}>
            {tc("cancel")}
          </Button>
          <Button onClick={handleSave} disabled={!loaded || saving}>
            {saving ? t("saving") : t("savePortalSettings")}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
