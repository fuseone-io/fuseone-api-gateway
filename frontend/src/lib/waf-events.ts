// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { CRS_GROUPS } from "@/lib/waf-profiles"
import { PAGE_SIZE, RANGES } from "@/lib/logs"
import type { LogRange, LogRecord } from "@/types/logs"

export interface WafEventFilters {
  range: LogRange
  /** `events`: blocked or detected. */
  verdict: "events" | "blocked" | "detected"
  profile: string
  /** A rule id. */
  rule: string
  client_ip: string
}

export const DEFAULT_WAF_FILTERS: WafEventFilters = {
  range: "24h",
  verdict: "events",
  profile: "",
  rule: "",
  client_ip: "",
}

/** The log engine query of the WAF's events. */
export function wafEventsQuery(f: WafEventFilters, now: number = Date.now(), cursor?: string): URLSearchParams {
  const q = new URLSearchParams()
  q.set("from", new Date(now - RANGES[f.range]).toISOString())
  q.set("to", new Date(now).toISOString())
  q.set("waf", f.verdict)
  if (f.profile.trim()) q.set("waf_profile", f.profile.trim())
  if (f.rule.trim()) q.set("waf_rule", f.rule.trim())
  if (f.client_ip.trim()) q.set("client_ip", f.client_ip.trim())
  q.set("limit", String(PAGE_SIZE))
  if (cursor) q.set("cursor", cursor)
  return q
}

/** The Core Rule Set group of a rule, by its id (942100: 942, SQL
 * injection): `anomaly` for the scoring and reporting rules, `custom` for
 * a profile's own. */
export function ruleGroup(id: number): string {
  const n = Math.floor(id / 1000)
  if ([949, 959, 980].includes(n)) return "anomaly"
  return CRS_GROUPS.find((g) => g.id === n)?.key ?? "custom"
}

export interface RuleCount {
  id: number
  msg: string
  group: string
  count: number
}

/** The rules the events matched, most matched first; the scoring rules,
 * which only say a request crossed the threshold, last. */
export function topRules(records: LogRecord[]): RuleCount[] {
  const counts = new Map<number, RuleCount>()
  for (const r of records) {
    for (const m of r.waf?.rules ?? []) {
      const c = counts.get(m.id) ?? { id: m.id, msg: m.msg, group: ruleGroup(m.id), count: 0 }
      c.count += 1
      counts.set(m.id, c)
    }
  }
  const scoring = (c: RuleCount) => (c.group === "anomaly" ? 1 : 0)
  return [...counts.values()].sort((a, b) => scoring(a) - scoring(b) || b.count - a.count || a.id - b.id)
}
