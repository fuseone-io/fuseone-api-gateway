// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { LogFilters, LogRange } from "@/types/logs"

export const RANGES: Record<LogRange, number> = {
  "15m": 15 * 60_000,
  "1h": 3_600_000,
  "6h": 6 * 3_600_000,
  "24h": 24 * 3_600_000,
  "7d": 7 * 24 * 3_600_000,
}

export const PAGE_SIZE = 100

export const DEFAULT_FILTERS: LogFilters = {
  range: "1h",
  route_id: "",
  consumer: "",
  status: "",
  method: "",
  client_ip: "",
  trace_id: "",
  q: "",
  callout: "",
}

/** The query string of a search: the range, both ends from one instant (the
 * log store refuses a range wider than its limit), the filters given, and
 * the previous page's cursor. */
export function logsQuery(f: LogFilters, now: number = Date.now(), cursor?: string): URLSearchParams {
  const q = new URLSearchParams()
  q.set("from", new Date(now - RANGES[f.range]).toISOString())
  q.set("to", new Date(now).toISOString())
  const fields: (keyof Omit<LogFilters, "range">)[] = [
    "route_id",
    "consumer",
    "status",
    "method",
    "client_ip",
    "trace_id",
    "q",
    "callout",
  ]
  for (const k of fields) {
    let v = f[k].trim()
    if (k === "trace_id") v = v.toLowerCase()
    if (v) q.set(k, v)
  }
  q.set("limit", String(PAGE_SIZE))
  if (cursor) q.set("cursor", cursor)
  return q
}

export type StatusTone = "success" | "info" | "warning" | "error"

/** How a status reads at a glance (stream connections refused are 1). */
export function statusTone(status: number): StatusTone {
  if (status >= 200 && status < 300) return "success"
  if (status >= 300 && status < 400) return "info"
  if (status >= 400 && status < 500) return "warning"
  return "error"
}

export function formatBytes(n: number): string {
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`
  return `${(n / (1024 * 1024)).toFixed(1)} MB`
}

export function formatLatency(ms: number): string {
  return ms < 1 ? `${ms.toFixed(2)} ms` : ms < 1000 ? `${ms.toFixed(1)} ms` : `${(ms / 1000).toFixed(2)} s`
}
