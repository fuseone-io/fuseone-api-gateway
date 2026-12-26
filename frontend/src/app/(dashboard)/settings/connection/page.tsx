// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useCallback, useEffect, useState } from "react"
import { useTranslations } from "next-intl"
import {
  CheckCircle2,
  ExternalLink,
  KeyRound,
  Loader2,
  Plug,
  RefreshCw,
  Server,
  XCircle,
} from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import { Skeleton } from "@/components/ui/skeleton"
import { Separator } from "@/components/ui/separator"
import { api } from "@/lib/api-client"
import { formatNumber } from "@/lib/metrics-utils"
import { useEnvironmentStore } from "@/stores/environment-store"
import { useGatewayHealthStore } from "@/stores/gateway-health-store"
import type { TestConnectionResult } from "@/types/environment"
import { toast } from "sonner"

interface TestState {
  loading: boolean
  result: TestConnectionResult | null
}

export default function ConnectionContent() {
  const t = useTranslations("settings.connection")
  const tc = useTranslations("common")
  const tm = useTranslations("monitoring.gateway")
  const { environments, activeEnvironmentId, fetchEnvironments } = useEnvironmentStore()
  const [loading, setLoading] = useState(true)
  const [testStates, setTestStates] = useState<Record<string, TestState>>({})
  const { byEnvironment: healthStates, fetchHealth } = useGatewayHealthStore()

  const load = useCallback(async () => {
    try {
      await fetchEnvironments()
    } catch {
      toast.error(t("failedToLoadEnvironments"))
    } finally {
      setLoading(false)
    }
  }, [fetchEnvironments, t])

  useEffect(() => {
    load()
  }, [load])

  // Join any pending monitoring read. Restart after an environment
  // switch, which cancels requests made under the old selection.
  useEffect(() => {
    if (loading) return
    for (const env of environments) void fetchHealth(env.id)
  }, [loading, environments, activeEnvironmentId, fetchHealth])

  const handleTest = async (envId: string) => {
    setTestStates((prev) => ({
      ...prev,
      [envId]: { loading: true, result: null },
    }))

    try {
      const result = await api.testEnvironmentConnection(envId)
      setTestStates((prev) => ({
        ...prev,
        [envId]: { loading: false, result },
      }))
      if (result.success) {
        toast.success(t("connectionSuccess", { ms: result.latency_ms ?? 0 }))
      } else {
        toast.error(result.message)
      }
    } catch (err) {
      setTestStates((prev) => ({
        ...prev,
        [envId]: {
          loading: false,
          result: { success: false, message: err instanceof Error ? err.message : "Connection failed" },
        },
      }))
      toast.error(err instanceof Error ? err.message : t("connectionFailed"))
    }
  }

  const handleRefreshAll = () => {
    environments.forEach((env) => fetchHealth(env.id))
  }

  const activeEnv = environments.find((e) => e.id === activeEnvironmentId)

  if (loading) {
    return (
      <div className="space-y-6">
        <div>
          <h3 className="text-lg font-semibold">{t("title")}</h3>
          <p className="text-sm text-muted-foreground mt-1">
            {t("heading")}
          </p>
        </div>
        <Skeleton className="h-[200px] rounded-lg" />
        <Skeleton className="h-[200px] rounded-lg" />
      </div>
    )
  }

  return (
    <div className="space-y-6">
      <div>
        <h3 className="text-lg font-semibold">{t("title")}</h3>
        <p className="text-sm text-muted-foreground mt-1">
          {t("heading")}
        </p>
      </div>

      {/* Active Environment Card */}
      {activeEnv ? (
        <div className="rounded-lg border bg-card p-6">
          <div className="flex items-center justify-between mb-5">
            <div className="flex items-center gap-3">
              <Server
                className="h-4 w-4 shrink-0"
                style={{ color: activeEnv.color || "#3b82f6" }}
              />
              <div>
                <h4 className="text-sm font-semibold">{activeEnv.name}</h4>
                <p className="text-xs text-muted-foreground">{t("activeEnvironment")}</p>
              </div>
            </div>
            <Button
              size="sm"
              variant="outline"
              onClick={() => handleTest(activeEnv.id)}
              disabled={testStates[activeEnv.id]?.loading}
            >
              {testStates[activeEnv.id]?.loading ? (
                <Loader2 className="h-3.5 w-3.5 mr-1.5 animate-spin" />
              ) : (
                <Plug className="h-3.5 w-3.5 mr-1.5" />
              )}
              {t("testConnection")}
            </Button>
          </div>

          {testStates[activeEnv.id]?.result && (
            <div
              className={`flex items-center gap-2 rounded-md px-3 py-2 text-sm mb-4 ${
                testStates[activeEnv.id].result!.success
                  ? "bg-green-500/10 text-green-700"
                  : "bg-red-500/10 text-red-700"
              }`}
            >
              {testStates[activeEnv.id].result!.success ? (
                <CheckCircle2 className="h-4 w-4 shrink-0" />
              ) : (
                <XCircle className="h-4 w-4 shrink-0" />
              )}
              <span>{testStates[activeEnv.id].result!.message}</span>
              {testStates[activeEnv.id].result!.latency_ms != null && (
                <Badge variant="secondary" className="ml-auto text-xs">
                  {testStates[activeEnv.id].result!.latency_ms}ms
                </Badge>
              )}
            </div>
          )}

          <Separator className="mb-4" />

          <div className="grid gap-3">
            <ConnectionField
              label={t("adminApi")}
              value={activeEnv.admin_url}
              icon={<KeyRound className="h-3.5 w-3.5" />}
            />
            <ConnectionField
              label={t("controlApi")}
              value={activeEnv.control_url || t("notConfigured")}
              muted={!activeEnv.control_url}
              icon={<Plug className="h-3.5 w-3.5" />}
            />
            <ConnectionField
              label={t("metricsEndpoint")}
              value={activeEnv.metrics_url || t("notConfigured")}
              muted={!activeEnv.metrics_url}
              icon={<Plug className="h-3.5 w-3.5" />}
            />
          </div>

        </div>
      ) : (
        <div className="py-8 text-center rounded-lg border border-dashed bg-muted/30">
          <Plug className="h-10 w-10 text-muted-foreground/30 mx-auto mb-3" />
          <p className="text-sm font-medium">{t("noActiveEnvironment")}</p>
          <p className="text-xs text-muted-foreground mt-1">
            {t("configureEnvironmentHint")}
          </p>
        </div>
      )}

      {/* All Environments Table Card */}
      {environments.length > 0 && (
        <div className="rounded-lg border bg-card p-6">
          <div className="flex items-center justify-between mb-5">
            <div>
              <h4 className="text-sm font-semibold">{t("allEnvironments")}</h4>
              <p className="text-xs text-muted-foreground mt-0.5">
                {t("environmentsCount", { count: environments.length })}
              </p>
            </div>
            <Button variant="ghost" size="sm" className="h-7 text-xs" onClick={handleRefreshAll}>
              <RefreshCw className="h-3 w-3 mr-1" />
              {t("refreshHealth")}
            </Button>
          </div>
          <div className="rounded-lg border">
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t("environment")}</TableHead>
                  <TableHead>{t("requests")}</TableHead>
                  <TableHead>{t("serverErrors")}</TableHead>
                  <TableHead>{t("controlPlaneRevision")}</TableHead>
                  <TableHead>{t("testConnection")}</TableHead>
                  <TableHead className="text-right">{tc("actions")}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {environments.map((env) => {
                  const testState = testStates[env.id]
                  const health = healthStates[env.id]
                  const h = health?.data
                  return (
                    <TableRow key={env.id}>
                      <TableCell>
                        <div className="flex items-center gap-2">
                          <Server
                            className="h-3.5 w-3.5 shrink-0"
                            style={{ color: env.color || "#3b82f6" }}
                          />
                          <span className="font-medium text-sm">{env.name}</span>
                          {env.id === activeEnvironmentId && (
                            <Badge variant="secondary" className="text-[9px] px-1.5 py-0">
                              {tc("active")}
                            </Badge>
                          )}
                          {env.is_default && (
                            <Badge variant="secondary" className="text-[9px] px-1.5 py-0 bg-amber-500/10 text-amber-600">
                              {tc("default")}
                            </Badge>
                          )}
                        </div>
                        {!health?.loading && h && !h.available && (
                          <div className="mt-1 text-xs text-muted-foreground">
                            <p>{tm("metricsUnavailable")}</p>
                            {h.message && <p className="max-w-sm whitespace-normal break-words">{h.message}</p>}
                          </div>
                        )}
                        {!health?.loading && h?.partial && (
                          <p className="mt-1 text-xs text-amber-700 dark:text-amber-400">
                            {tm("partial", {
                              ok: h.sources?.filter((source) => source.available).length ?? 0,
                              total: h.sources?.length ?? 0,
                            })}
                          </p>
                        )}
                      </TableCell>
                      <TableCell>
                        {health?.loading ? (
                          <Loader2 className="h-3 w-3 animate-spin text-muted-foreground" />
                        ) : h?.available && h.total_requests != null ? (
                          <span className="text-xs font-mono tabular-nums">{formatNumber(h.total_requests)}</span>
                        ) : (
                          <span className="text-xs text-muted-foreground">—</span>
                        )}
                      </TableCell>
                      <TableCell>
                        {health?.loading ? (
                          <Loader2 className="h-3 w-3 animate-spin text-muted-foreground" />
                        ) : h?.available && h.gw ? (
                          <span className="text-xs font-mono tabular-nums">{formatNumber(h.gw.server_errors)}</span>
                        ) : (
                          <span className="text-xs text-muted-foreground">—</span>
                        )}
                      </TableCell>
                      <TableCell>
                        {health?.loading ? (
                          <Loader2 className="h-3 w-3 animate-spin text-muted-foreground" />
                        ) : h?.available && h.gw && h.gw.control_plane_revision != null ? (
                          <span className="text-xs font-mono tabular-nums">{h.gw.control_plane_revision}</span>
                        ) : (
                          <span className="text-xs text-muted-foreground">—</span>
                        )}
                      </TableCell>
                      <TableCell>
                        {testState?.result ? (
                          <Badge
                            variant="outline"
                            className={`text-xs ${
                              testState.result.success
                                ? "bg-green-500/10 text-green-600 border-green-200"
                                : "bg-red-500/10 text-red-600 border-red-200"
                            }`}
                          >
                            {testState.result.success
                              ? `OK (${testState.result.latency_ms}ms)`
                              : t("failed")}
                          </Badge>
                        ) : (
                          <span className="text-xs text-muted-foreground">—</span>
                        )}
                      </TableCell>
                      <TableCell className="text-right">
                        <Button
                          variant="outline"
                          size="sm"
                          className="h-7 text-xs"
                          onClick={() => handleTest(env.id)}
                          disabled={testState?.loading}
                        >
                          {testState?.loading ? (
                            <Loader2 className="h-3 w-3 mr-1 animate-spin" />
                          ) : (
                            <Plug className="h-3 w-3 mr-1" />
                          )}
                          {tc("test")}
                        </Button>
                      </TableCell>
                    </TableRow>
                  )
                })}
              </TableBody>
            </Table>
          </div>
        </div>
      )}

      <div className="flex items-center gap-2 text-xs text-muted-foreground">
        <ExternalLink className="h-3 w-3" />
        <span>
          {t("editHint")}
        </span>
      </div>
    </div>
  )
}

function ConnectionField({
  label,
  value,
  muted,
  icon,
}: {
  label: string
  value: string
  muted?: boolean
  icon: React.ReactNode
}) {
  return (
    <div className="flex items-center gap-3">
      <div className="text-muted-foreground">{icon}</div>
      <div className="min-w-0">
        <p className="text-xs text-muted-foreground">{label}</p>
        <p
          className={`text-sm font-mono truncate ${
            muted ? "text-muted-foreground/60 italic" : ""
          }`}
        >
          {value}
        </p>
      </div>
    </div>
  )
}
