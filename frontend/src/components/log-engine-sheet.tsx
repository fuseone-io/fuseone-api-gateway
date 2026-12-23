// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import { useTranslations } from "next-intl"
import { toast } from "sonner"
import { CheckCircle2, Loader2, Plug, XCircle } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetFooter,
  SheetHeader,
  SheetTitle,
} from "@/components/ui/sheet"
import { api } from "@/lib/api-client"
import type { Environment } from "@/types/environment"
import type { LogEngine, LogEngineTestResult, LogEngineType } from "@/types/logs"

/** Where an environment's access logs are read: none, or the API Gateway's
 * own log store (read through `fuseone-gw logs serve`). */
export function LogEngineSheet({ env, onClose }: { env: Environment | null; onClose: () => void }) {
  const t = useTranslations("logEngine")
  const tc = useTranslations("common")
  // Local form state, loaded each time the sheet opens.
  const [saved, setSaved] = useState<LogEngine | null>(null)
  const [engine, setEngine] = useState<LogEngineType>("none")
  const [url, setUrl] = useState("")
  const [token, setToken] = useState("")
  const [clearToken, setClearToken] = useState(false)
  const [storeEnv, setStoreEnv] = useState("")
  const [saving, setSaving] = useState(false)
  const [testing, setTesting] = useState(false)
  const [result, setResult] = useState<LogEngineTestResult | null>(null)

  useEffect(() => {
    if (!env) return
    setResult(null)
    setToken("")
    setClearToken(false)
    api
      .getLogEngine(env.id)
      .then((e) => {
        setSaved(e)
        setEngine(e.engine)
        setUrl(e.url)
        setStoreEnv(e.store_environment)
      })
      .catch((err) => toast.error(err.message))
  }, [env])

  if (!env) return null

  const test = async () => {
    setTesting(true)
    try {
      setResult(await api.testLogEngine(env.id, { url, ...(token ? { token } : {}) }))
    } catch (err) {
      setResult({ success: false, message: err instanceof Error ? err.message : String(err), latency_ms: 0 })
    } finally {
      setTesting(false)
    }
  }

  const save = async () => {
    setSaving(true)
    try {
      await api.putLogEngine(env.id, {
        engine,
        url,
        store_environment: storeEnv,
        ...(token ? { token } : {}),
        ...(clearToken ? { clear_token: true } : {}),
      })
      toast.success(t("saved", { name: env.name }))
      onClose()
    } catch (err) {
      toast.error(err instanceof Error ? err.message : String(err))
    } finally {
      setSaving(false)
    }
  }

  return (
    <Sheet open={!!env} onOpenChange={(o) => !o && onClose()}>
      <SheetContent side="right" className="flex w-full flex-col sm:max-w-lg">
        <SheetHeader>
          <SheetTitle>{t("title", { name: env.name })}</SheetTitle>
          <SheetDescription>{t("description")}</SheetDescription>
        </SheetHeader>
        <div className="flex-1 space-y-5 overflow-y-auto px-4">
          <div className="space-y-2">
            <Label>{t("engine")}</Label>
            <Select value={engine} onValueChange={(v) => setEngine(v as LogEngineType)}>
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="none">{t("none")}</SelectItem>
                <SelectItem value="logstore">{t("logstore")}</SelectItem>
              </SelectContent>
            </Select>
            <p className="text-xs text-muted-foreground">{t(engine === "logstore" ? "logstoreHint" : "noneHint")}</p>
          </div>

          {engine === "logstore" && (
            <>
              <div className="space-y-2">
                <Label htmlFor="log-engine-url">{t("url")}</Label>
                <Input
                  id="log-engine-url"
                  placeholder="http://fuseone-gw-logs:9095"
                  value={url}
                  onChange={(e) => setUrl(e.target.value)}
                />
                <p className="text-xs text-muted-foreground">{t("urlHint")}</p>
              </div>
              <div className="space-y-2">
                <Label htmlFor="log-engine-token">{t("token")}</Label>
                <Input
                  id="log-engine-token"
                  type="password"
                  autoComplete="off"
                  placeholder={saved?.has_token && !clearToken ? t("tokenKept") : ""}
                  value={token}
                  onChange={(e) => {
                    setToken(e.target.value)
                    setClearToken(false)
                  }}
                />
                {saved?.has_token && (
                  <label className="flex items-center gap-2 text-xs text-muted-foreground">
                    <input
                      type="checkbox"
                      checked={clearToken}
                      onChange={(e) => {
                        setClearToken(e.target.checked)
                        if (e.target.checked) setToken("")
                      }}
                    />
                    {t("clearToken")}
                  </label>
                )}
              </div>
              <div className="space-y-2">
                <Label htmlFor="log-engine-env">{t("storeEnvironment")}</Label>
                <Input
                  id="log-engine-env"
                  placeholder={env.slug}
                  value={storeEnv}
                  onChange={(e) => setStoreEnv(e.target.value)}
                />
                <p className="text-xs text-muted-foreground">{t("storeEnvironmentHint", { slug: env.slug })}</p>
              </div>
              <div className="space-y-2">
                <Button variant="outline" size="sm" onClick={test} disabled={!url || testing}>
                  {testing ? <Loader2 className="mr-2 h-4 w-4 animate-spin" /> : <Plug className="mr-2 h-4 w-4" />}
                  {t("test")}
                </Button>
                {result && (
                  <div className="flex items-start gap-2 text-xs">
                    {result.success ? (
                      <CheckCircle2 className="mt-0.5 h-3.5 w-3.5 shrink-0 text-emerald-500" />
                    ) : (
                      <XCircle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-destructive" />
                    )}
                    <span className={result.success ? "text-emerald-600" : "text-destructive"}>
                      {result.success
                        ? t("testOk", {
                            ms: result.latency_ms,
                            environments: (result.environments ?? []).join(", ") || "—",
                          })
                        : result.message}
                    </span>
                  </div>
                )}
              </div>
            </>
          )}
        </div>
        <SheetFooter>
          <Button variant="outline" onClick={onClose}>
            {tc("cancel")}
          </Button>
          <Button onClick={save} disabled={saving || (engine === "logstore" && !url)}>
            {saving && <Loader2 className="mr-2 h-4 w-4 animate-spin" />}
            {tc("save")}
          </Button>
        </SheetFooter>
      </SheetContent>
    </Sheet>
  )
}
