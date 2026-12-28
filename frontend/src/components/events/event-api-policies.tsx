// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useState } from "react"
import { useTranslations } from "next-intl"
import { Pencil, Plus, Trash2 } from "lucide-react"

import { Button } from "@/components/ui/button"
import { Label } from "@/components/ui/label"
import { Textarea } from "@/components/ui/textarea"
import { Sheet, SheetContent, SheetTitle } from "@/components/ui/sheet"
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { PluginFormRenderer } from "@/components/flow/plugin-form-renderer"
import { PolicyGallery } from "@/components/flow/policy-gallery"
import { PLUGINS, getCategoryMeta } from "@/lib/constants"
import { PLUGIN_FORM_REGISTRY } from "@/lib/plugin-forms"
import {
  EVENT_API_EXCLUDED_PLUGINS,
  parsePolicyConfig,
  withPolicy,
  withoutPolicy,
  type Policies,
} from "@/lib/event-api-policies"

interface EventApiPoliciesProps {
  value: Policies
  onChange: (policies: Policies) => void
  disabled?: boolean
}

/**
 * The Event API's policies: the plugins on each of its routes. A plugin
 * with a form is configured with it, any other as JSON.
 */
export function EventApiPolicies({ value, onChange, disabled = false }: EventApiPoliciesProps) {
  const t = useTranslations("eventApis.policies")
  const tc = useTranslations("common")
  const [picking, setPicking] = useState(false)
  const [editing, setEditing] = useState<string | null>(null)
  const [config, setConfig] = useState<Record<string, unknown>>({})
  const [json, setJson] = useState("")
  const [error, setError] = useState<"invalidJson" | "notObject" | null>(null)

  const label = (name: string) => PLUGINS.find((p) => p.name === name)?.label || name
  const form = editing ? PLUGIN_FORM_REGISTRY[editing] : undefined

  const open = (name: string) => {
    const current = value[name] ?? {}
    setEditing(name)
    setConfig(current)
    setJson(JSON.stringify(current, null, 2))
    setError(null)
  }

  const apply = () => {
    if (!editing) return
    let next = config
    if (!form) {
      const parsed = parsePolicyConfig(json)
      if ("error" in parsed) {
        setError(parsed.error)
        return
      }
      next = parsed.config
    }
    onChange(withPolicy(value, editing, next))
    setEditing(null)
  }

  const names = Object.keys(value)

  return (
    <div className="space-y-3">
      {names.length === 0 ? (
        <p className="py-4 text-center text-sm text-muted-foreground">{t("empty")}</p>
      ) : (
        names.map((name) => {
          const def = PLUGINS.find((p) => p.name === name)
          const cat = def ? getCategoryMeta(def.category) : null
          return (
            <div key={name} className="flex items-center justify-between rounded-lg border p-3">
              <div className="flex min-w-0 items-center gap-3">
                {cat && <div className={`h-2 w-2 shrink-0 rounded-full ${cat.color}`} />}
                <div className="min-w-0">
                  <p className="truncate text-sm font-medium">{label(name)}</p>
                  {label(name) !== name && <p className="truncate font-mono text-xs text-muted-foreground">{name}</p>}
                </div>
              </div>
              {!disabled && (
                <div className="flex shrink-0 items-center gap-1">
                  <Button variant="ghost" size="icon" className="h-8 w-8" aria-label={t("edit", { plugin: name })} onClick={() => open(name)}>
                    <Pencil className="h-3.5 w-3.5" />
                  </Button>
                  <Button
                    variant="ghost"
                    size="icon"
                    className="h-8 w-8 text-destructive"
                    aria-label={t("remove", { plugin: name })}
                    onClick={() => onChange(withoutPolicy(value, name))}
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </Button>
                </div>
              )}
            </div>
          )
        })
      )}
      {!disabled && (
        <Button variant="outline" size="sm" onClick={() => setPicking(true)}>
          <Plus className="mr-2 h-4 w-4" />
          {t("add")}
        </Button>
      )}

      <Sheet open={picking} onOpenChange={setPicking}>
        <SheetContent side="right" className="p-0 sm:max-w-sm">
          <SheetTitle className="sr-only">{t("add")}</SheetTitle>
          {picking && (
            <PolicyGallery
              onAddPolicy={(name) => {
                setPicking(false)
                open(name)
              }}
              existingPolicies={names}
              excludePlugins={[...EVENT_API_EXCLUDED_PLUGINS]}
            />
          )}
        </SheetContent>
      </Sheet>

      <Dialog open={editing !== null} onOpenChange={(o) => !o && setEditing(null)}>
        <DialogContent className="max-h-[80vh] overflow-y-auto sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>{t("configure", { plugin: editing ? label(editing) : "" })}</DialogTitle>
          </DialogHeader>
          <div className="py-2">
            {form ? (
              <PluginFormRenderer formDef={form} config={config} onChange={setConfig} readOnly={false} />
            ) : (
              <div className="space-y-2">
                <Label htmlFor="event-api-policy-json">{t("configurationJson")}</Label>
                <Textarea
                  id="event-api-policy-json"
                  value={json}
                  onChange={(e) => {
                    setJson(e.target.value)
                    setError(null)
                  }}
                  className="min-h-[200px] font-mono text-sm"
                  placeholder="{}"
                  aria-invalid={error !== null}
                />
                {error && <p className="text-xs text-destructive">{t(error)}</p>}
              </div>
            )}
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setEditing(null)}>
              {tc("cancel")}
            </Button>
            <Button onClick={apply}>{t("apply")}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
