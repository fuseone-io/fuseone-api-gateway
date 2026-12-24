// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useMemo, useState } from "react"
import Link from "next/link"
import { useLocale, useTranslations } from "next-intl"
import { RefreshCw, Search, Settings2, ShieldAlert, ShieldX, Eye } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import { Input } from "@/components/ui/input"
import { Skeleton } from "@/components/ui/skeleton"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { useLogsStore } from "@/stores/logs-store"
import { useWafEventsStore } from "@/stores/waf-events-store"
import { useWafProfileStore } from "@/stores/waf-profile-store"
import { RANGES } from "@/lib/logs"
import { topRules, type WafEventFilters } from "@/lib/waf-events"
import type { LogRange, LogRecord } from "@/types/logs"

const ANY = "*" // Outside the profile ID alphabet.

function time(iso: string, locale: string): string {
  return new Date(iso).toLocaleString(locale, {
    month: "short",
    day: "2-digit",
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
  })
}

function Verdict({ verdict, t }: { verdict?: string; t: (k: string) => string }) {
  return verdict === "blocked" ? (
    <Badge variant="destructive">{t("blocked")}</Badge>
  ) : (
    <Badge className="bg-amber-500/15 text-amber-700 hover:bg-amber-500/15 dark:text-amber-400">
      {t("detected")}
    </Badge>
  )
}

export function WafEvents() {
  const t = useTranslations("waf.events")
  const tw = useTranslations("waf")
  const tl = useTranslations("logs")
  const locale = useLocale()
  const configured = useLogsStore((s) => s.configured)
  const checkEngine = useLogsStore((s) => s.checkEngine)
  const profiles = useWafProfileStore((s) => s.profiles)
  const { filters, records, nextCursor, loading, error, setFilters, search, loadMore } = useWafEventsStore()
  // Local UI state: the event open in the side panel.
  const [open, setOpen] = useState<LogRecord | null>(null)

  useEffect(() => {
    checkEngine()
  }, [checkEngine])

  useEffect(() => {
    if (configured) search()
  }, [configured, search])

  const rules = useMemo(() => topRules(records), [records])
  const blocked = records.filter((r) => r.waf?.verdict === "blocked").length

  const filterBy = (patch: Partial<WafEventFilters>) => {
    setFilters(patch)
    setOpen(null)
    search()
  }

  if (configured === false) {
    return (
      <div className="rounded-xl border border-dashed bg-card p-10 text-center shadow-sm">
        <ShieldAlert className="mx-auto mb-3 h-10 w-10 text-muted-foreground" />
        <p className="font-medium">{tl("notConfigured")}</p>
        <p className="mx-auto mt-1 max-w-lg text-sm text-muted-foreground">{t("notConfiguredHint")}</p>
        <Button asChild variant="outline" className="mt-4">
          <Link href="/settings/environments">
            <Settings2 className="mr-2 h-4 w-4" />
            {tl("configure")}
          </Link>
        </Button>
      </div>
    )
  }

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center gap-2 rounded-xl border bg-card p-3 shadow-sm">
        <Select value={filters.range} onValueChange={(v) => filterBy({ range: v as LogRange })}>
          <SelectTrigger className="h-9 w-32">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {(Object.keys(RANGES) as LogRange[]).map((r) => (
              <SelectItem key={r} value={r}>
                {tl(`range.${r}`)}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <Select
          value={filters.verdict}
          onValueChange={(v) => filterBy({ verdict: v as WafEventFilters["verdict"] })}
        >
          <SelectTrigger className="h-9 w-40">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="events">{t("allEvents")}</SelectItem>
            <SelectItem value="blocked">{t("blocked")}</SelectItem>
            <SelectItem value="detected">{t("detected")}</SelectItem>
          </SelectContent>
        </Select>
        <Select value={filters.profile || ANY} onValueChange={(v) => filterBy({ profile: v === ANY ? "" : v })}>
          <SelectTrigger className="h-9 w-44">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value={ANY}>{t("anyProfile")}</SelectItem>
            {profiles.map((p) => (
              <SelectItem key={p.id} value={p.id}>
                {p.name || p.id}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <Input
          className="h-9 w-32"
          inputMode="numeric"
          placeholder={t("rule")}
          value={filters.rule}
          onChange={(e) => setFilters({ rule: e.target.value })}
          onKeyDown={(e) => e.key === "Enter" && search()}
        />
        <Input
          className="h-9 w-40"
          placeholder={t("client")}
          value={filters.client_ip}
          onChange={(e) => setFilters({ client_ip: e.target.value })}
          onKeyDown={(e) => e.key === "Enter" && search()}
        />
        <Button size="sm" className="h-9" onClick={() => search()} disabled={loading}>
          <Search className="mr-2 h-4 w-4" />
          {tl("search")}
        </Button>
        <Button size="sm" variant="ghost" className="ml-auto h-9" onClick={() => search()} disabled={loading}>
          <RefreshCw className={`h-4 w-4 ${loading ? "animate-spin" : ""}`} />
        </Button>
      </div>

      {error && (
        <div className="rounded-lg border border-destructive/40 bg-destructive/10 p-3 text-sm text-destructive">{error}</div>
      )}

      <div className="grid gap-4 lg:grid-cols-[1fr_2fr]">
        <div className="grid grid-cols-2 gap-4 lg:grid-cols-1">
          <div className="rounded-xl border bg-card p-4 shadow-sm">
            <div className="flex items-center gap-2 text-sm text-muted-foreground">
              <ShieldX className="h-4 w-4" />
              {t("blocked")}
            </div>
            <div className="mt-1 text-2xl font-semibold tabular-nums">{blocked}</div>
          </div>
          <div className="rounded-xl border bg-card p-4 shadow-sm">
            <div className="flex items-center gap-2 text-sm text-muted-foreground">
              <Eye className="h-4 w-4" />
              {t("detected")}
            </div>
            <div className="mt-1 text-2xl font-semibold tabular-nums">{records.length - blocked}</div>
          </div>
          <p className="col-span-2 text-xs text-muted-foreground lg:col-span-1">
            {t("countsHint", { count: records.length })}
          </p>
        </div>
        <div className="rounded-xl border bg-card shadow-sm">
          <div className="border-b px-4 py-3 text-sm font-medium">{t("topRules")}</div>
          {rules.length === 0 ? (
            <p className="p-4 text-sm text-muted-foreground">{t("noRules")}</p>
          ) : (
            <div className="divide-y">
              {rules.slice(0, 8).map((r) => (
                <button
                  key={r.id}
                  type="button"
                  className="flex w-full items-center gap-3 px-4 py-2 text-left text-sm hover:bg-muted/50"
                  onClick={() => filterBy({ rule: String(r.id) })}
                  title={t("filterRule")}
                >
                  <span className="w-16 shrink-0 font-mono text-xs">{r.id}</span>
                  <span className="min-w-0 flex-1 truncate">{r.msg || "—"}</span>
                  <Badge variant="outline" className="shrink-0 text-[10px]">
                    {r.group === "anomaly" ? t("anomaly") : r.group === "custom" ? t("custom") : tw(`group.${r.group}`)}
                  </Badge>
                  <span className="w-10 shrink-0 text-right tabular-nums text-muted-foreground">{r.count}</span>
                </button>
              ))}
            </div>
          )}
        </div>
      </div>

      <div className="overflow-hidden rounded-xl border bg-card shadow-sm">
        <Table>
          <TableHeader>
            <TableRow className="bg-muted/50 hover:bg-muted/50">
              <TableHead>{tl("time")}</TableHead>
              <TableHead>{t("verdict")}</TableHead>
              <TableHead>{t("profile")}</TableHead>
              <TableHead>{tl("request")}</TableHead>
              <TableHead>{t("client")}</TableHead>
              <TableHead>{t("rules")}</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {loading && records.length === 0 ? (
              Array.from({ length: 4 }).map((_, i) => (
                <TableRow key={i}>
                  {Array.from({ length: 6 }).map((_, j) => (
                    <TableCell key={j}>
                      <Skeleton className="h-4 w-full" />
                    </TableCell>
                  ))}
                </TableRow>
              ))
            ) : records.length === 0 ? (
              <TableRow>
                <TableCell colSpan={6} className="py-12 text-center text-muted-foreground">
                  {t("empty")}
                </TableCell>
              </TableRow>
            ) : (
              records.map((r, index) => (
                <TableRow key={`${r.id}:${index}`} className="cursor-pointer" onClick={() => setOpen(r)}>
                  <TableCell className="whitespace-nowrap text-xs tabular-nums">{time(r.time, locale)}</TableCell>
                  <TableCell>
                    <Verdict verdict={r.waf?.verdict} t={t} />
                  </TableCell>
                  <TableCell className="font-mono text-xs">{r.waf?.profile}</TableCell>
                  <TableCell className="max-w-[28rem]">
                    <div className="truncate font-mono text-xs">
                      <span className="font-semibold">{r.method}</span> {r.host}
                      {r.uri}
                    </div>
                  </TableCell>
                  <TableCell className="font-mono text-xs">{r.client_ip}</TableCell>
                  <TableCell>
                    <div className="flex flex-wrap gap-1">
                      {(r.waf?.rules ?? []).map((m) => (
                        <Badge key={m.id} variant="outline" className="font-mono text-[10px] font-normal" title={m.msg}>
                          {m.id}
                        </Badge>
                      ))}
                    </div>
                  </TableCell>
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
      </div>

      {nextCursor && (
        <div className="flex justify-center">
          <Button variant="outline" onClick={() => loadMore()} disabled={loading}>
            {tl("loadMore")}
          </Button>
        </div>
      )}

      <Sheet open={!!open} onOpenChange={(o) => !o && setOpen(null)}>
        <SheetContent className="w-full overflow-y-auto sm:max-w-xl">
          {open && (
            <>
              <SheetHeader>
                <SheetTitle className="flex items-center gap-2">
                  <Verdict verdict={open.waf?.verdict} t={t} />
                  <span className="truncate font-mono text-sm">
                    {open.method} {open.uri}
                  </span>
                </SheetTitle>
                <SheetDescription>{time(open.time, locale)}</SheetDescription>
              </SheetHeader>
              <div className="grid gap-4 px-4 pb-6">
                <div className="grid gap-1 text-sm">
                  <div className="grid grid-cols-[8rem_1fr] gap-2">
                    <span className="text-muted-foreground">{t("profile")}</span>
                    <span className="font-mono text-xs">{open.waf?.profile}</span>
                  </div>
                  <div className="grid grid-cols-[8rem_1fr] gap-2">
                    <span className="text-muted-foreground">{tl("host")}</span>
                    <span className="break-all font-mono text-xs">{open.host}</span>
                  </div>
                  <div className="grid grid-cols-[8rem_1fr] gap-2">
                    <span className="text-muted-foreground">{tl("route")}</span>
                    <span className="font-mono text-xs">{open.route_id}</span>
                  </div>
                  <div className="grid grid-cols-[8rem_1fr] gap-2">
                    <span className="text-muted-foreground">{t("client")}</span>
                    <button
                      type="button"
                      className="text-left font-mono text-xs underline-offset-2 hover:underline"
                      onClick={() => filterBy({ client_ip: open.client_ip })}
                    >
                      {open.client_ip}
                    </button>
                  </div>
                  <div className="grid grid-cols-[8rem_1fr] gap-2">
                    <span className="text-muted-foreground">{tl("status")}</span>
                    <span className="tabular-nums">{open.status}</span>
                  </div>
                  {open.user_agent && (
                    <div className="grid grid-cols-[8rem_1fr] gap-2">
                      <span className="text-muted-foreground">{tl("userAgent")}</span>
                      <span className="break-all text-xs">{open.user_agent}</span>
                    </div>
                  )}
                </div>
                <div className="grid gap-2">
                  <p className="text-sm font-medium">{t("rules")}</p>
                  {(open.waf?.rules ?? []).map((m) => (
                    <button
                      key={m.id}
                      type="button"
                      className="flex items-start gap-3 rounded-md border p-2 text-left text-sm hover:bg-muted/50"
                      onClick={() => filterBy({ rule: String(m.id) })}
                    >
                      <span className="font-mono text-xs">{m.id}</span>
                      <span className="text-xs">{m.msg || "—"}</span>
                    </button>
                  ))}
                  <p className="text-xs text-muted-foreground">{t("exceptionHint")}</p>
                </div>
              </div>
            </>
          )}
        </SheetContent>
      </Sheet>
    </div>
  )
}
