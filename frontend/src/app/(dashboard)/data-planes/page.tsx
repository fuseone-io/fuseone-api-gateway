// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import { useLocale, useTranslations } from "next-intl"
import { toast } from "sonner"
import { Server, MoreHorizontal, Ban, RefreshCw, TriangleAlert } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Badge } from "@/components/ui/badge"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog"
import { Skeleton } from "@/components/ui/skeleton"
import { PageHeader } from "@/components/page-header"
import { useDataPlaneStore } from "@/stores/data-plane-store"
import { dataPlaneStatus, type DataPlaneState } from "@/lib/data-planes"

const STATE_STYLE: Record<DataPlaneState, string> = {
  online: "bg-emerald-600/15 text-emerald-700 dark:text-emerald-400 hover:bg-emerald-600/15",
  offline: "bg-amber-500/15 text-amber-700 dark:text-amber-400 hover:bg-amber-500/15",
  never: "bg-muted text-muted-foreground hover:bg-muted",
  revoked: "bg-destructive/15 text-destructive hover:bg-destructive/15",
  expired: "bg-destructive/15 text-destructive hover:bg-destructive/15",
}

function relative(iso: string | null, locale: string, never: string): string {
  if (!iso) return never
  const secs = Math.round((new Date(iso).getTime() - Date.now()) / 1000)
  const rtf = new Intl.RelativeTimeFormat(locale, { numeric: "auto" })
  const abs = Math.abs(secs)
  if (abs < 60) return rtf.format(secs, "second")
  if (abs < 3600) return rtf.format(Math.round(secs / 60), "minute")
  if (abs < 86400) return rtf.format(Math.round(secs / 3600), "hour")
  return rtf.format(Math.round(secs / 86400), "day")
}

export default function DataPlanesPage() {
  const t = useTranslations("dataPlanes")
  const tc = useTranslations("common")
  const locale = useLocale()
  const { dataPlanes, revision, loading, fetchDataPlanes, revoke } = useDataPlaneStore()
  // Local UI state: the data plane pending revocation.
  const [revokeName, setRevokeName] = useState<string | null>(null)

  useEffect(() => {
    const load = () => fetchDataPlanes().catch((err) => toast.error(err.message))
    load()
    const timer = setInterval(load, 30_000)
    return () => clearInterval(timer)
  }, [fetchDataPlanes])

  const handleRevoke = async () => {
    if (!revokeName) return
    try {
      await revoke(revokeName)
      toast.success(t("revoked", { name: revokeName }))
    } catch (err) {
      toast.error(err instanceof Error ? err.message : t("revokeFailed"))
    } finally {
      setRevokeName(null)
    }
  }

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("title")}
        description={t("description")}
        icon={<Server className="h-6 w-6" />}
        actions={
          <Button variant="outline" onClick={() => fetchDataPlanes().catch((e) => toast.error(e.message))}>
            <RefreshCw className={`mr-2 h-4 w-4 ${loading ? "animate-spin" : ""}`} />
            {t("refresh")}
          </Button>
        }
      />

      <div className="grid gap-3 sm:grid-cols-2">
        <div className="rounded-xl border bg-card p-4 shadow-sm">
          <p className="text-xs text-muted-foreground">{t("currentRevision")}</p>
          <p className="text-2xl font-semibold tabular-nums">{revision}</p>
        </div>
        <div className="rounded-xl border bg-card p-4 text-sm text-muted-foreground shadow-sm">
          <p>{t("issueHint")}</p>
          <code className="mt-2 block rounded bg-muted px-2 py-1 font-mono text-xs text-foreground">
            control-plane dp issue --env &lt;environment&gt; --name &lt;name&gt;
          </code>
        </div>
      </div>

      <div className="overflow-hidden rounded-xl border bg-card shadow-sm">
        <Table>
          <TableHeader>
            <TableRow className="bg-muted/50 hover:bg-muted/50">
              <TableHead>{t("name")}</TableHead>
              <TableHead>{t("status")}</TableHead>
              <TableHead title={t("revisionHint")}>{t("revision")}</TableHead>
              <TableHead>{t("lastSeen")}</TableHead>
              <TableHead>{t("version")}</TableHead>
              <TableHead>{t("certificate")}</TableHead>
              <TableHead className="w-[70px]" />
            </TableRow>
          </TableHeader>
          <TableBody>
            {loading && dataPlanes.length === 0 ? (
              Array.from({ length: 3 }).map((_, i) => (
                <TableRow key={i}>
                  {Array.from({ length: 7 }).map((_, j) => (
                    <TableCell key={j}>
                      <Skeleton className="h-4 w-full" />
                    </TableCell>
                  ))}
                </TableRow>
              ))
            ) : dataPlanes.length === 0 ? (
              <TableRow>
                <TableCell colSpan={7} className="py-12 text-center">
                  <div className="flex flex-col items-center gap-2">
                    <Server className="h-8 w-8 text-muted-foreground" />
                    <p className="text-muted-foreground">{t("empty")}</p>
                  </div>
                </TableCell>
              </TableRow>
            ) : (
              dataPlanes.map((dp) => {
                const s = dataPlaneStatus(dp, revision)
                const active = s.state !== "revoked"
                return (
                  <TableRow key={dp.id} className={active ? undefined : "opacity-60"}>
                    <TableCell>
                      <div className="font-medium">{dp.name}</div>
                      <div className="font-mono text-xs text-muted-foreground">
                        {[dp.hostname, dp.last_addr].filter(Boolean).join(" · ") || dp.cert_serial}
                      </div>
                    </TableCell>
                    <TableCell>
                      <Badge className={STATE_STYLE[s.state]}>{t(`state.${s.state}`)}</Badge>
                    </TableCell>
                    <TableCell className="tabular-nums">
                      {dp.last_seen_at ? (
                        <span className={s.inSync ? undefined : "text-amber-600 dark:text-amber-400"}>
                          {dp.last_revision}
                          {!s.inSync && active && ` · ${t("behind", { n: revision - dp.last_revision })}`}
                        </span>
                      ) : (
                        <span className="text-muted-foreground">–</span>
                      )}
                    </TableCell>
                    <TableCell className="text-sm">{relative(dp.last_seen_at, locale, t("never"))}</TableCell>
                    <TableCell className="font-mono text-xs">
                      {dp.version || "–"}
                      {dp.stream_ports && (
                        <div className="text-muted-foreground" title={t("streamPortsHint")}>
                          {t("streamPorts", { ports: dp.stream_ports })}
                        </div>
                      )}
                    </TableCell>
                    <TableCell className="text-sm">
                      <span className={s.expiresSoon ? "inline-flex items-center gap-1 text-amber-600 dark:text-amber-400" : undefined}>
                        {s.expiresSoon && <TriangleAlert className="h-3.5 w-3.5" />}
                        {t("expires", { when: relative(dp.cert_expires_at, locale, "") })}
                      </span>
                    </TableCell>
                    <TableCell>
                      {active && (
                        <DropdownMenu>
                          <DropdownMenuTrigger asChild>
                            <Button variant="ghost" size="icon" className="h-8 w-8">
                              <MoreHorizontal className="h-4 w-4" />
                            </Button>
                          </DropdownMenuTrigger>
                          <DropdownMenuContent align="end">
                            <DropdownMenuItem className="text-destructive" onClick={() => setRevokeName(dp.name)}>
                              <Ban className="mr-2 h-4 w-4" />
                              {t("revoke")}
                            </DropdownMenuItem>
                          </DropdownMenuContent>
                        </DropdownMenu>
                      )}
                    </TableCell>
                  </TableRow>
                )
              })
            )}
          </TableBody>
        </Table>
      </div>

      <AlertDialog open={!!revokeName} onOpenChange={() => setRevokeName(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("revokeTitle", { name: revokeName ?? "" })}</AlertDialogTitle>
            <AlertDialogDescription>{t("revokeConfirm")}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{tc("cancel")}</AlertDialogCancel>
            <AlertDialogAction
              onClick={handleRevoke}
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
            >
              {t("revoke")}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  )
}
