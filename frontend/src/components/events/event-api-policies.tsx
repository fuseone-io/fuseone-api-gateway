// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useRef, useState } from "react"
import { useTranslations } from "next-intl"
import { Pencil, Plus, Trash2 } from "lucide-react"

import { Button } from "@/components/ui/button"
import { Label } from "@/components/ui/label"
import { Textarea } from "@/components/ui/textarea"
import { Sheet, SheetContent, SheetDescription, SheetTitle } from "@/components/ui/sheet"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { PluginFormRenderer } from "@/components/flow/plugin-form-renderer"
import { PolicyGallery } from "@/components/flow/policy-gallery"
import { PLUGINS, getCategoryMeta } from "@/lib/constants"
import { PLUGIN_FORM_REGISTRY, type PluginFieldDef, type PluginFormDef } from "@/lib/plugin-forms"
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

// The shared auth forms include application credentials. Only the route
// settings belong on an Event API and in its deployment snapshots.
function routeForm(name: string): PluginFormDef | undefined {
  let fields: PluginFieldDef[]
  switch (name) {
    case "key-auth":
      fields = [
        { key: "header", label: "Header Name", type: "string", placeholder: "apikey" },
        { key: "query", label: "Query Param", type: "string", placeholder: "apikey" },
      ]
      break
    case "basic-auth":
      fields = []
      break
    case "jwt-auth":
      fields = [
        { key: "header", label: "Header Name", type: "string", placeholder: "authorization" },
        { key: "query", label: "Query Param", type: "string", placeholder: "jwt" },
        { key: "cookie", label: "Cookie", type: "string", placeholder: "jwt" },
        { key: "key_claim_name", label: "Key Claim Name", type: "string", placeholder: "key" },
        { key: "claims_to_verify", label: "Claims to Verify", type: "string-array" },
      ]
      break
    case "hmac-auth":
      fields = [
        { key: "clock_skew", label: "Clock Skew", type: "integer", defaultValue: 300, min: 0, suffix: "s" },
        { key: "signed_headers", label: "Signed Headers", type: "string-array", placeholder: "date" },
        { key: "allowed_algorithms", label: "Allowed Algorithms", type: "string-array" },
        { key: "validate_request_body", label: "Validate Request Body", type: "boolean" },
        { key: "max_req_body_size", label: "Max Request Body Size", type: "integer", min: 1 },
      ]
      break
    default:
      return Object.hasOwn(PLUGIN_FORM_REGISTRY, name) ? PLUGIN_FORM_REGISTRY[name] : undefined
  }
  fields.push(
    { key: "hide_credentials", label: "Hide Credentials", type: "boolean" },
    { key: "realm", label: "Realm", type: "string" },
    { key: "anonymous_consumer", label: "Anonymous Consumer", type: "string" },
  )
  return { pluginName: name, groups: [{ title: "Configuration", fields }] }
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
  const [raw, setRaw] = useState(false)
  const editor = useRef<HTMLDivElement>(null)
  const [error, setError] = useState<"invalidJson" | "notObject" | null>(null)

  const label = (name: string) => PLUGINS.find((p) => p.name === name)?.label || name
  const form = editing ? routeForm(editing) : undefined

  const open = (name: string) => {
    const current = value[name] ?? {}
    setEditing(name)
    setRaw(false)
    setConfig(current)
    setJson(JSON.stringify(current, null, 2))
    setError(null)
  }

  function readConfig() {
    if (form && !raw) {
      // JSON fields keep incomplete text locally and emit only valid values.
      const invalid = editor.current?.querySelector<HTMLElement>('[aria-invalid="true"]')
      if (invalid) {
        invalid.focus()
        return null
      }
      return config
    }
    const parsed = parsePolicyConfig(json)
    if ("error" in parsed) {
      setError(parsed.error)
      return null
    }
    return parsed.config
  }

  function switchEditor() {
    const next = readConfig()
    if (!next) return
    if (raw) setConfig(next)
    else setJson(JSON.stringify(next, null, 2))
    setRaw(!raw)
  }

  const apply = () => {
    const next = readConfig()
    if (!editing || !next) return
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
          <SheetDescription className="sr-only">{t("description")}</SheetDescription>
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
            <DialogDescription className="sr-only">{t("description")}</DialogDescription>
          </DialogHeader>
          {form && (
            <Button variant="outline" size="sm" onClick={switchEditor}>
              {raw ? t("useForm") : t("editJson")}
            </Button>
          )}
          <div ref={editor} className="py-2">
            {form && !raw ? (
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
