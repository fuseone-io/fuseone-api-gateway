// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useCallback, useEffect, useMemo, useState } from "react"
import { useLocale, useTranslations } from "next-intl"
import {
  Activity,
  CheckCircle2,
  Database,
  GitCommitHorizontal,
  HardDrive,
  Loader2,
  Network,
  RefreshCw,
  Server,
  ServerCrash,
  TriangleAlert,
  Waypoints,
  XCircle,
} from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Progress } from "@/components/ui/progress"
import { Skeleton } from "@/components/ui/skeleton"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import {
  DataPlaneRevision,
  DataPlaneStateBadge,
  DataPlaneTrafficBadge,
  relativeTime,
} from "@/components/data-plane-status"
import { dataPlaneStatus } from "@/lib/data-planes"
import { useDataPlaneStore } from "@/stores/data-plane-store"
import { useEnvironmentStore } from "@/stores/environment-store"
import { useGatewayHealthStore } from "@/stores/gateway-health-store"
import type { GatewayHealth } from "@/types/environment"

const REFRESH_MS = 30_000

function formatNumber(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}K`
  return String(n)
}

export function GatewayTab() {
  const t = useTranslations("monitoring.gateway")
  const tc = useTranslations("common")
  const { environments, activeEnvironmentId, fetchEnvironments, loading: envLoading } = useEnvironmentStore()
  const { dataPlanes, revision, loading: dpLoading, error: dpError, loadedAt, fetchDataPlanes } = useDataPlaneStore()
  const { byEnvironment, fetchHealth } = useGatewayHealthStore()
  // The clock the data planes' contact is judged by: it moves on even when
  // reads fail, so a list that stopped updating does not stay green.
  const [now, setNow] = useState(() => Date.now())

  useEffect(() => {
    if (environments.length === 0) fetchEnvironments()
  }, [environments.length, fetchEnvironments])

  const activeEnv = environments.find((e) => e.id === activeEnvironmentId)

  const refresh = useCallback(async () => {
    if (!activeEnvironmentId) return
    // A failure is shown in the panel (the store keeps why).
    await Promise.allSettled([fetchDataPlanes(), fetchHealth(activeEnvironmentId)])
    setNow(Date.now())
  }, [activeEnvironmentId, fetchDataPlanes, fetchHealth])

  // The active environment's list and metrics, each now and 30 s after its
  // own read ends: a slow read is never overtaken, and a slow list does not
  // hold the metrics (nor these the list). Again at each switch.
  useEffect(() => {
    if (!activeEnvironmentId) return
    let stopped = false
    const timers: (ReturnType<typeof setTimeout> | undefined)[] = []
    const every = (read: () => Promise<unknown>) => {
      const slot = timers.push(undefined) - 1
      const loop = async () => {
        await read().catch(() => undefined)
        if (stopped) return
        setNow(Date.now())
        timers[slot] = setTimeout(loop, REFRESH_MS)
      }
      loop()
    }
    every(fetchDataPlanes)
    every(() => fetchHealth(activeEnvironmentId))
    return () => {
      stopped = true
      timers.forEach(clearTimeout)
    }
  }, [activeEnvironmentId, fetchDataPlanes, fetchHealth])

  useEffect(() => {
    const clock = setInterval(() => setNow(Date.now()), REFRESH_MS / 2)
    return () => clearInterval(clock)
  }, [])

  // The other environments' health, once.
  useEffect(() => {
    environments.forEach((env) => {
      if (env.id !== activeEnvironmentId && !byEnvironment[env.id]) fetchHealth(env.id)
    })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [environments.length])

  if (envLoading && environments.length === 0) {
    return (
      <div className="space-y-6">
        <Skeleton className="h-[200px] rounded-lg" />
        <Skeleton className="h-[200px] rounded-lg" />
      </div>
    )
  }

  if (!activeEnv) {
    return (
      <div className="py-12 text-center rounded-lg border border-dashed bg-muted/30">
        <Server className="h-10 w-10 text-muted-foreground/30 mx-auto mb-3" />
        <p className="text-sm font-medium">{t("noActiveEnvironment")}</p>
        <p className="text-xs text-muted-foreground mt-1">{t("configureEnvironment")}</p>
      </div>
    )
  }

  const health = byEnvironment[activeEnv.id]
  const loading = dpLoading || health?.loading

  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between">
        <div className="flex items-center gap-3">
          <Server className="h-4 w-4 shrink-0" style={{ color: activeEnv.color || "#3b82f6" }} />
          <div>
            <h4 className="text-sm font-semibold">{activeEnv.name}</h4>
            <p className="text-xs text-muted-foreground">{t("activeEnvironment")}</p>
          </div>
        </div>
        <Button variant="outline" size="sm" onClick={() => void refresh()} disabled={!!loading}>
          {loading ? <Loader2 className="h-3.5 w-3.5 mr-1.5 animate-spin" /> : <RefreshCw className="h-3.5 w-3.5 mr-1.5" />}
          {tc("refresh")}
        </Button>
      </div>

      <DataPlanesPanel
        dataPlanes={dataPlanes}
        revision={revision}
        loading={dpLoading}
        error={dpError}
        loadedAt={loadedAt}
        now={now}
      />

      <div className="rounded-lg border bg-card p-6">
        <h4 className="text-sm font-semibold mb-4">{t("metrics")}</h4>
        {health?.data ? (
          <MetricsPanel health={health.data} />
        ) : (
          <Skeleton className="h-[120px] rounded-lg" />
        )}
      </div>

      {environments.length > 1 && (
        <EnvironmentsSummary activeId={activeEnv.id} onRefresh={() => environments.forEach((e) => fetchHealth(e.id))} />
      )}
    </div>
  )
}

function DataPlanesPanel({
  dataPlanes,
  revision,
  loading,
  error,
  loadedAt,
  now,
}: {
  dataPlanes: ReturnType<typeof useDataPlaneStore.getState>["dataPlanes"]
  revision: number
  loading: boolean
  error: string | null
  loadedAt: number | null
  now: number
}) {
  const t = useTranslations("monitoring.gateway")
  const td = useTranslations("dataPlanes")
  const locale = useLocale()
  const rows = useMemo(
    () =>
      dataPlanes
        .map((dp) => ({ dp, s: dataPlaneStatus(dp, revision, now) }))
        .filter(({ s }) => s.state !== "revoked"),
    [dataPlanes, revision, now],
  )
  const online = rows.filter(({ s }) => s.state === "online").length
  const inSync = rows.filter(({ s }) => s.state === "online" && s.inSync).length
  const refusing = rows.filter(({ s }) => s.refused).length
  const withErrors = rows.filter(({ s }) => s.traffic === "serving" && s.errors.length > 0).length

  return (
    <div className="rounded-lg border bg-card p-6">
      <div className="flex flex-wrap items-start justify-between gap-2 mb-4">
        <div>
          <h4 className="text-sm font-semibold">{t("dataPlanes")}</h4>
          <p className="text-xs text-muted-foreground mt-0.5">{t("dataPlanesHint")}</p>
        </div>
        <div className="flex flex-wrap items-center gap-2 text-xs">
          {loadedAt !== null && <Badge variant="outline">{t("desiredRevision", { n: revision })}</Badge>}
          {rows.length > 0 && (
            <Badge variant="outline">{t("summary", { online, total: rows.length, inSync })}</Badge>
          )}
          {refusing > 0 && (
            <Badge className="bg-destructive/15 text-destructive hover:bg-destructive/15">
              <TriangleAlert className="h-3 w-3 mr-1" />
              {t("refusing", { n: refusing })}
            </Badge>
          )}
          {withErrors > 0 && (
            <Badge className="bg-amber-500/15 text-amber-700 dark:text-amber-400 hover:bg-amber-500/15">
              <TriangleAlert className="h-3 w-3 mr-1" />
              {t("withErrors", { n: withErrors })}
            </Badge>
          )}
        </div>
      </div>
      {error && (
        <div className="mb-4 flex items-start gap-2 rounded-md border border-amber-500/40 bg-amber-500/10 px-3 py-2 text-xs">
          <TriangleAlert className="h-3.5 w-3.5 mt-0.5 shrink-0 text-amber-600" />
          <div>
            <p>{t("listFailed", { error })}</p>
            {loadedAt !== null && (
              <p className="text-muted-foreground">
                {t("listFrom", { when: relativeTime(new Date(loadedAt).toISOString(), locale, "") })}
              </p>
            )}
          </div>
        </div>
      )}
      {loadedAt === null && (loading || error) ? (
        loading && !error ? <Skeleton className="h-[96px] rounded-md" /> : null
      ) : loading && rows.length === 0 ? (
        <Skeleton className="h-[96px] rounded-md" />
      ) : rows.length === 0 ? (
        <div className="py-8 text-center rounded-md border border-dashed bg-muted/30">
          <ServerCrash className="h-8 w-8 text-muted-foreground/30 mx-auto mb-2" />
          <p className="text-sm text-muted-foreground">{t("noDataPlanes")}</p>
        </div>
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>{td("name")}</TableHead>
              <TableHead>{t("controlPlane")}</TableHead>
              <TableHead>{t("traffic")}</TableHead>
              <TableHead title={td("revisionHint")}>{t("revision")}</TableHead>
              <TableHead>{t("lastContact")}</TableHead>
              <TableHead>{t("version")}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.map(({ dp, s }) => (
              <TableRow key={dp.id}>
                <TableCell>
                  <div className="font-medium">{dp.name}</div>
                  <div className="font-mono text-xs text-muted-foreground">{dp.hostname || dp.cert_serial}</div>
                </TableCell>
                <TableCell>
                  <DataPlaneStateBadge state={s.state} />
                </TableCell>
                <TableCell>
                  <DataPlaneTrafficBadge traffic={s.traffic} />
                </TableCell>
                <TableCell className="tabular-nums">
                  <DataPlaneRevision dp={dp} status={s} revision={revision} />
                </TableCell>
                <TableCell className="text-sm">{relativeTime(dp.last_seen_at, locale, td("never"))}</TableCell>
                <TableCell className="font-mono text-xs">{dp.version || "–"}</TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
    </div>
  )
}

function MetricsPanel({ health }: { health: GatewayHealth }) {
  const t = useTranslations("monitoring.gateway")
  if (!health.available) {
    return (
      <div className="flex items-start gap-3">
        <XCircle className="h-5 w-5 text-muted-foreground shrink-0" />
        <div>
          <p className="text-sm font-medium">{t("metricsUnavailable")}</p>
          {health.message && <p className="text-xs text-muted-foreground break-all">{health.message}</p>}
          <p className="text-xs text-muted-foreground mt-1">{t("metricsHint")}</p>
        </div>
      </div>
    )
  }
  const sources = health.sources ?? []
  return (
    <div className="space-y-4">
      {health.partial && (
        <div className="flex items-center gap-2 text-xs text-amber-700 dark:text-amber-400">
          <TriangleAlert className="h-3.5 w-3.5 shrink-0" />
          {t("partial", { ok: sources.filter((s) => s.available).length, total: sources.length })}
        </div>
      )}
      {health.gw ? <GwMetrics health={health} /> : <LegacyMetrics health={health} />}
      <Sources health={health} />
    </div>
  )
}

function Stat({
  icon: Icon,
  color,
  label,
  value,
  warn,
}: {
  icon: typeof Activity
  color: string
  label: string
  value: string | number
  warn?: boolean
}) {
  return (
    <div className="rounded-md border p-3">
      <div className="flex items-center gap-1.5 mb-2">
        <Icon className={`h-3.5 w-3.5 ${color}`} />
        <span className="text-xs text-muted-foreground">{label}</span>
      </div>
      <div className={`text-2xl font-bold tabular-nums ${warn ? "text-destructive" : ""}`}>{value}</div>
    </div>
  )
}

function GwMetrics({ health }: { health: GatewayHealth }) {
  const t = useTranslations("monitoring.gateway")
  const g = health.gw!
  return (
    <div className="grid grid-cols-2 gap-4 sm:grid-cols-3">
      <Stat icon={Activity} color="text-emerald-500" label={t("totalRequests")} value={formatNumber(g.total_requests)} />
      <Stat icon={TriangleAlert} color="text-red-500" label={t("serverErrors")} value={formatNumber(g.server_errors)} />
      <Stat icon={GitCommitHorizontal} color="text-blue-500" label={t("controlPlaneRevision")} value={g.control_plane_revision ?? "–"} />
      <Stat icon={XCircle} color="text-amber-500" label={t("reloadErrors")} value={g.reload_errors} warn={g.reload_errors > 0} />
      <Stat icon={Waypoints} color="text-purple-500" label={t("streamConnections")} value={g.stream_connections} />
      <Stat icon={Database} color="text-slate-500" label={t("logStorePending")} value={formatNumber(g.logstore_pending)} />
    </div>
  )
}

/** A gateway from before fuseone-gw: connections, shared memory, its config store. */
function LegacyMetrics({ health }: { health: GatewayHealth }) {
  const t = useTranslations("monitoring.gateway")
  const memPct = health.shared_memory?.used_pct ?? 0
  return (
    <div className="grid grid-cols-2 gap-4 sm:grid-cols-4">
      {health.connections && (
        <div className="rounded-md border p-3">
          <div className="flex items-center gap-1.5 mb-2">
            <Network className="h-3.5 w-3.5 text-blue-500" />
            <span className="text-xs text-muted-foreground">{t("connections")}</span>
          </div>
          <div className="text-2xl font-bold tabular-nums">{health.connections?.active ?? 0}</div>
          <div className="flex gap-3 mt-1 text-[10px] text-muted-foreground">
            <span>R:{health.connections?.reading ?? 0}</span>
            <span>W:{health.connections?.writing ?? 0}</span>
            <span>I:{health.connections?.waiting ?? 0}</span>
          </div>
        </div>
      )}
      {health.shared_memory && (
        <div className="rounded-md border p-3">
          <div className="flex items-center gap-1.5 mb-2">
            <HardDrive className="h-3.5 w-3.5 text-purple-500" />
            <span className="text-xs text-muted-foreground">{t("sharedMemory")}</span>
          </div>
          <div className="text-2xl font-bold tabular-nums">
            {memPct}
            <span className="text-sm font-normal text-muted-foreground">%</span>
          </div>
          <Progress value={memPct} className="h-1.5 mt-1.5" />
        </div>
      )}
      {health.etcd_reachable !== undefined && (
        <div className="rounded-md border p-3">
          <div className="flex items-center gap-1.5 mb-2">
            <Database className="h-3.5 w-3.5 text-amber-500" />
            <span className="text-xs text-muted-foreground">{t("etcd")}</span>
          </div>
          <div className="flex items-center gap-2">
            {health.etcd_reachable ? (
              <>
                <CheckCircle2 className="h-5 w-5 text-emerald-500" />
                <span className="text-sm font-medium text-emerald-600">{t("reachable")}</span>
              </>
            ) : (
              <>
                <XCircle className="h-5 w-5 text-destructive" />
                <span className="text-sm font-medium text-destructive">{t("unreachable")}</span>
              </>
            )}
          </div>
        </div>
      )}
      <Stat icon={Activity} color="text-emerald-500" label={t("totalRequests")} value={formatNumber(health.total_requests ?? 0)} />
    </div>
  )
}

/** Each metrics URL, when there are several or one did not answer. */
function Sources({ health }: { health: GatewayHealth }) {
  const t = useTranslations("monitoring.gateway")
  const sources = health.sources ?? []
  if (sources.length < 2 && sources.every((s) => s.available)) return null
  return (
    <div>
      <p className="text-xs text-muted-foreground mb-1.5">{t("sources")}</p>
      <ul className="space-y-1 text-xs">
        {sources.map((s, i) => (
          <li key={`${s.url}-${i}`} className="flex items-center gap-2">
            {s.available ? (
              <CheckCircle2 className="h-3.5 w-3.5 text-emerald-500 shrink-0" />
            ) : (
              <XCircle className="h-3.5 w-3.5 text-destructive shrink-0" />
            )}
            <span className="font-mono truncate">{s.url}</span>
            <span className="text-muted-foreground shrink-0">
              {s.available ? `${s.latency_ms} ms` : s.message || t("sourceDown")}
            </span>
          </li>
        ))}
      </ul>
    </div>
  )
}

function EnvironmentsSummary({ activeId, onRefresh }: { activeId: string; onRefresh: () => void }) {
  const t = useTranslations("monitoring.gateway")
  const tc = useTranslations("common")
  const { environments } = useEnvironmentStore()
  const { byEnvironment } = useGatewayHealthStore()
  return (
    <div className="rounded-lg border bg-card p-6">
      <div className="flex items-center justify-between mb-5">
        <div>
          <h4 className="text-sm font-semibold">{t("allEnvironments")}</h4>
          <p className="text-xs text-muted-foreground mt-0.5">{t("healthAcrossEnvs", { count: environments.length })}</p>
        </div>
        <Button variant="ghost" size="sm" className="h-7 text-xs" onClick={onRefresh}>
          <RefreshCw className="h-3 w-3 mr-1" />
          {tc("refreshAll")}
        </Button>
      </div>
      <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
        {environments.map((env) => {
          const health = byEnvironment[env.id]
          const h = health?.data
          return (
            <div key={env.id} className={`rounded-lg border p-4 ${env.id === activeId ? "border-primary/40 bg-primary/5" : ""}`}>
              <div className="flex items-center gap-2 mb-3">
                <Server className="h-3.5 w-3.5 shrink-0" style={{ color: env.color || "#3b82f6" }} />
                <span className="text-sm font-medium truncate">{env.name}</span>
                {env.id === activeId && (
                  <Badge variant="secondary" className="text-[9px] px-1.5 py-0 ml-auto">
                    {tc("active")}
                  </Badge>
                )}
              </div>
              {health?.loading && !h ? (
                <div className="flex items-center gap-2 text-xs text-muted-foreground">
                  <Loader2 className="h-3 w-3 animate-spin" />
                  {tc("loading")}
                </div>
              ) : h?.available ? (
                <div className="grid grid-cols-2 gap-3">
                  <div>
                    <p className="text-[10px] text-muted-foreground mb-0.5">{t("totalRequests")}</p>
                    <p className="text-sm font-bold tabular-nums">{formatNumber(h.total_requests ?? 0)}</p>
                  </div>
                  {h.gw ? (
                    <>
                      <div>
                        <p className="text-[10px] text-muted-foreground mb-0.5">{t("serverErrors")}</p>
                        <p className="text-sm font-bold tabular-nums">{formatNumber(h.gw.server_errors)}</p>
                      </div>
                      <div>
                        <p className="text-[10px] text-muted-foreground mb-0.5">{t("controlPlaneRevision")}</p>
                        <p className="text-sm font-bold tabular-nums">{h.gw.control_plane_revision ?? "–"}</p>
                      </div>
                    </>
                  ) : (
                    <>
                      {h.connections && (
                        <div>
                          <p className="text-[10px] text-muted-foreground mb-0.5">{t("connections")}</p>
                          <p className="text-sm font-bold tabular-nums">{h.connections.active ?? 0}</p>
                        </div>
                      )}
                      {h.etcd_reachable !== undefined && (
                        <div>
                          <p className="text-[10px] text-muted-foreground mb-0.5">{t("etcd")}</p>
                          <span className={`text-xs ${h.etcd_reachable ? "text-emerald-600" : "text-destructive"}`}>
                            {h.etcd_reachable ? t("ok") : t("down")}
                          </span>
                        </div>
                      )}
                    </>
                  )}
                </div>
              ) : (
                <div className="flex items-center gap-1.5 text-xs text-muted-foreground">
                  <XCircle className="h-3 w-3" />
                  {t("metricsUnavailable")}
                </div>
              )}
            </div>
          )
        })}
      </div>
    </div>
  )
}
