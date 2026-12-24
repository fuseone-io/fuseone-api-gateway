// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import Link from "next/link"
import { useLocale, useTranslations } from "next-intl"
import { Logs, RefreshCw, Search, X, Settings2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Input } from "@/components/ui/input"
import { Skeleton } from "@/components/ui/skeleton"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Sheet, SheetContent, SheetHeader, SheetTitle, SheetDescription } from "@/components/ui/sheet"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { PageHeader } from "@/components/page-header"
import { CalloutEvents } from "@/components/logs/callout-events"
import { useLogsStore } from "@/stores/logs-store"
import { RANGES, formatBytes, formatLatency, statusTone, type StatusTone } from "@/lib/logs"
import type { LogFilters, LogRange, LogRecord } from "@/types/logs"

const TONE: Record<StatusTone, string> = {
  success: "bg-emerald-600/15 text-emerald-700 dark:text-emerald-400 hover:bg-emerald-600/15",
  info: "bg-sky-500/15 text-sky-700 dark:text-sky-400 hover:bg-sky-500/15",
  warning: "bg-amber-500/15 text-amber-700 dark:text-amber-400 hover:bg-amber-500/15",
  error: "bg-destructive/15 text-destructive hover:bg-destructive/15",
}

const STATUS_OPTIONS = ["", "2xx", "3xx", "4xx", "5xx"]

const CALLOUT_OPTIONS = ["", "events", "rejected", "failed", "failed_ignored", "ok", "dispatched"]

function time(iso: string, locale: string): string {
  return new Date(iso).toLocaleString(locale, {
    month: "short",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
    fractionalSecondDigits: 3,
  })
}

function Detail({ label, value, mono }: { label: string; value: React.ReactNode; mono?: boolean }) {
  if (value === null || value === undefined || value === "") return null
  return (
    <div className="grid grid-cols-[9rem_1fr] gap-2 py-1.5 text-sm">
      <span className="text-muted-foreground">{label}</span>
      <span className={`break-all ${mono ? "font-mono text-xs" : ""}`}>{value}</span>
    </div>
  )
}

export default function LogsPage() {
  const t = useTranslations("logs")
  const locale = useLocale()
  const {
    configured,
    filters,
    records,
    nextCursor,
    scanned,
    loading,
    error,
    setFilters,
    resetFilters,
    checkEngine,
    search,
    loadMore,
  } = useLogsStore()
  // Local UI state: the record open in the side panel.
  const [open, setOpen] = useState<LogRecord | null>(null)

  useEffect(() => {
    checkEngine()
  }, [checkEngine])

  useEffect(() => {
    if (configured) search()
  }, [configured, search])

  const field = (key: keyof Omit<LogFilters, "range" | "status" | "callout">, placeholder: string, width = "w-40") => (
    <Input
      className={`h-9 ${width}`}
      placeholder={placeholder}
      value={filters[key]}
      onChange={(e) => setFilters({ [key]: e.target.value })}
      onKeyDown={(e) => e.key === "Enter" && search()}
    />
  )

  const filterBy = (patch: Partial<LogFilters>) => {
    setFilters(patch)
    setOpen(null)
    search()
  }

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("title")}
        description={t("description")}
        icon={<Logs className="h-6 w-6" />}
        actions={
          configured ? (
            <Button variant="outline" onClick={() => search()} disabled={loading}>
              <RefreshCw className={`mr-2 h-4 w-4 ${loading ? "animate-spin" : ""}`} />
              {t("refresh")}
            </Button>
          ) : undefined
        }
      />

      {configured === false && (
        <div className="rounded-xl border border-dashed bg-card p-10 text-center shadow-sm">
          <Logs className="mx-auto mb-3 h-10 w-10 text-muted-foreground" />
          <p className="font-medium">{t("notConfigured")}</p>
          <p className="mx-auto mt-1 max-w-lg text-sm text-muted-foreground">{t("notConfiguredHint")}</p>
          <Button asChild variant="outline" className="mt-4">
            <Link href="/settings/environments">
              <Settings2 className="mr-2 h-4 w-4" />
              {t("configure")}
            </Link>
          </Button>
        </div>
      )}

      {configured && (
        <>
          <div className="flex flex-wrap items-center gap-2 rounded-xl border bg-card p-3 shadow-sm">
            <Select value={filters.range} onValueChange={(v) => setFilters({ range: v as LogRange })}>
              <SelectTrigger className="h-9 w-32">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {(Object.keys(RANGES) as LogRange[]).map((r) => (
                  <SelectItem key={r} value={r}>
                    {t(`range.${r}`)}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Select
              value={filters.status || "any"}
              onValueChange={(v) => setFilters({ status: v === "any" ? "" : v })}
            >
              <SelectTrigger className="h-9 w-32">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {STATUS_OPTIONS.map((s) => (
                  <SelectItem key={s || "any"} value={s || "any"}>
                    {s || t("anyStatus")}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <Select
              value={filters.callout || "any"}
              onValueChange={(v) => setFilters({ callout: v === "any" ? "" : v })}
            >
              <SelectTrigger className="h-9 w-44" aria-label={t("callouts.filter")}>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {CALLOUT_OPTIONS.map((c) => (
                  <SelectItem key={c || "any"} value={c || "any"}>
                    {c ? t(`callouts.only.${c}`) : t("callouts.any")}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            {field("route_id", t("route"))}
            {field("consumer", t("consumer"))}
            {field("client_ip", t("clientIp"), "w-36")}
            {field("trace_id", t("traceId"), "w-64")}
            {field("q", t("text"), "w-56")}
            <Button className="h-9" onClick={() => search()} disabled={loading}>
              <Search className="mr-2 h-4 w-4" />
              {t("search")}
            </Button>
            <Button
              variant="ghost"
              className="h-9"
              onClick={() => {
                resetFilters()
                search()
              }}
            >
              <X className="mr-2 h-4 w-4" />
              {t("clear")}
            </Button>
          </div>

          {error && (
            <div className="rounded-xl border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive">
              {error}
            </div>
          )}

          <div className="overflow-hidden rounded-xl border bg-card shadow-sm">
            <Table>
              <TableHeader>
                <TableRow className="bg-muted/50 hover:bg-muted/50">
                  <TableHead className="w-44">{t("time")}</TableHead>
                  <TableHead className="w-20">{t("status")}</TableHead>
                  <TableHead className="w-20">{t("method")}</TableHead>
                  <TableHead>{t("request")}</TableHead>
                  <TableHead>{t("route")}</TableHead>
                  <TableHead>{t("consumer")}</TableHead>
                  <TableHead className="text-right">{t("latency")}</TableHead>
                  <TableHead>{t("clientIp")}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {loading && records.length === 0
                  ? Array.from({ length: 8 }).map((_, i) => (
                      <TableRow key={i}>
                        <TableCell colSpan={8}>
                          <Skeleton className="h-5 w-full" />
                        </TableCell>
                      </TableRow>
                    ))
                  : records.map((r, index) => (
                      <TableRow key={`${r.id}:${index}`} className="cursor-pointer" onClick={() => setOpen(r)}>
                        <TableCell className="whitespace-nowrap font-mono text-xs">{time(r.time, locale)}</TableCell>
                        <TableCell>
                          <Badge className={TONE[statusTone(r.status)]}>{r.status}</Badge>
                        </TableCell>
                        <TableCell className="font-mono text-xs">{r.kind === "stream" ? r.protocol : r.method}</TableCell>
                        <TableCell className="max-w-md truncate font-mono text-xs" title={r.uri ?? ""}>
                          {r.kind === "stream" ? (r.upstream_addr ?? "—") : `${r.host ?? ""}${r.uri ?? ""}`}
                        </TableCell>
                        <TableCell className="text-sm">{r.route_id ?? "—"}</TableCell>
                        <TableCell className="text-sm">{r.consumer ?? "—"}</TableCell>
                        <TableCell className="text-right font-mono text-xs tabular-nums">
                          {formatLatency(r.latency_ms)}
                        </TableCell>
                        <TableCell className="font-mono text-xs">{r.client_ip}</TableCell>
                      </TableRow>
                    ))}
                {!loading && records.length === 0 && (
                  <TableRow>
                    <TableCell colSpan={8} className="py-10 text-center text-sm text-muted-foreground">
                      {t("empty")}
                    </TableCell>
                  </TableRow>
                )}
              </TableBody>
            </Table>
          </div>

          <div className="flex items-center justify-between text-xs text-muted-foreground">
            <span>
              {scanned &&
                t("scanned", {
                  records: records.length,
                  files: scanned.files,
                  skipped: scanned.row_groups_skipped,
                  groups: scanned.row_groups,
                })}
            </span>
            {nextCursor && (
              <Button variant="outline" size="sm" onClick={() => loadMore()} disabled={loading}>
                {t("loadMore")}
              </Button>
            )}
          </div>
        </>
      )}

      <Sheet open={!!open} onOpenChange={(o) => !o && setOpen(null)}>
        <SheetContent side="right" className="w-full overflow-y-auto sm:max-w-xl">
          {open && (
            <>
              <SheetHeader>
                <SheetTitle className="flex items-center gap-2">
                  <Badge className={TONE[statusTone(open.status)]}>{open.status}</Badge>
                  <span className="font-mono text-sm">
                    {open.kind === "stream" ? open.protocol : `${open.method} ${open.uri ?? ""}`}
                  </span>
                </SheetTitle>
                <SheetDescription className="font-mono text-xs">{open.id}</SheetDescription>
              </SheetHeader>
              <div className="divide-y px-4">
                <Detail label={t("time")} value={open.time} mono />
                <Detail label={t("kind")} value={open.kind} />
                <Detail
                  label={t("route")}
                  value={
                    open.route_id && (
                      <button className="underline" onClick={() => filterBy({ route_id: open.route_id ?? "" })}>
                        {open.route_id}
                      </button>
                    )
                  }
                />
                <Detail label={t("service")} value={open.service_id} />
                <Detail
                  label={t("consumer")}
                  value={
                    open.consumer && (
                      <button className="underline" onClick={() => filterBy({ consumer: open.consumer ?? "" })}>
                        {open.consumer}
                      </button>
                    )
                  }
                />
                <Detail label={t("host")} value={open.host} mono />
                <Detail label={t("uri")} value={open.uri} mono />
                <Detail label={t("protocol")} value={open.protocol} />
                <Detail label={t("clientIp")} value={open.client_ip} mono />
                <Detail label={t("userAgent")} value={open.user_agent} mono />
                <Detail label={t("upstream")} value={open.upstream_addr} mono />
                <Detail label={t("upstreamStatus")} value={open.upstream_status} />
                <Detail label={t("latency")} value={formatLatency(open.latency_ms)} />
                <Detail
                  label={t("upstreamLatency")}
                  value={open.upstream_latency_ms !== null ? formatLatency(open.upstream_latency_ms) : null}
                />
                <Detail label={t("requestBytes")} value={formatBytes(open.request_bytes)} />
                <Detail label={t("responseBytes")} value={formatBytes(open.response_bytes)} />
                <Detail
                  label={t("traceId")}
                  value={
                    open.trace_id && (
                      <button
                        className="font-mono text-xs underline"
                        onClick={() => filterBy({ trace_id: open.trace_id ?? "", range: "7d" })}
                      >
                        {open.trace_id}
                      </button>
                    )
                  }
                />
                <Detail label={t("spanId")} value={open.span_id} mono />
              </div>
              {open.callouts && open.callouts.length > 0 && (
                <div className="space-y-2 px-4 pb-4">
                  <h3 className="text-sm font-medium">{t("callouts.title")}</h3>
                  <CalloutEvents events={open.callouts} />
                </div>
              )}
            </>
          )}
        </SheetContent>
      </Sheet>
    </div>
  )
}
