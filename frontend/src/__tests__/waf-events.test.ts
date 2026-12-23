// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, beforeEach, vi } from "vitest"
import { DEFAULT_WAF_FILTERS, ruleGroup, topRules, wafEventsQuery } from "@/lib/waf-events"
import type { LogRecord } from "@/types/logs"

vi.mock("@/lib/api-client", () => ({
  api: { searchLogs: vi.fn(), getCurrentLogEngine: vi.fn() },
}))

import { api } from "@/lib/api-client"
import { useWafEventsStore } from "@/stores/waf-events-store"

const NOW = Date.parse("2026-12-23T12:00:00Z")

function event(verdict: "blocked" | "detected", rules: [number, string][], profile = "public"): LogRecord {
  return {
    id: Math.random().toString(36),
    time: "2026-12-23T11:59:00Z",
    kind: "http",
    route_id: "orders",
    service_id: null,
    consumer: null,
    method: "GET",
    host: "api.example.com",
    uri: "/orders?id=1' or 1=1",
    status: verdict === "blocked" ? 403 : 200,
    client_ip: "203.0.113.7",
    protocol: "HTTP/1.1",
    upstream_addr: null,
    upstream_status: null,
    latency_ms: 1,
    upstream_latency_ms: null,
    request_bytes: 100,
    response_bytes: 200,
    user_agent: null,
    trace_id: null,
    span_id: null,
    waf: { profile, verdict, rules: rules.map(([id, msg]) => ({ id, msg })) },
  }
}

describe("wafEventsQuery", () => {
  it("asks the log engine for the WAF's events in the range", () => {
    const q = wafEventsQuery({ ...DEFAULT_WAF_FILTERS, range: "24h" }, NOW)
    expect(q.get("waf")).toBe("events")
    expect(q.get("from")).toBe("2026-12-22T12:00:00.000Z")
    expect(new Date(q.get("to")!).getTime()).toBe(NOW)
    expect(q.has("waf_profile")).toBe(false)
  })

  it("narrows by verdict, profile, rule and client", () => {
    const q = wafEventsQuery(
      { range: "1h", verdict: "blocked", profile: "public", rule: " 942100 ", client_ip: "203.0.113.7" },
      NOW,
      "c1",
    )
    expect(Object.fromEntries(q)).toMatchObject({
      waf: "blocked",
      waf_profile: "public",
      waf_rule: "942100",
      client_ip: "203.0.113.7",
      cursor: "c1",
    })
  })
})

describe("ruleGroup", () => {
  it("names the Core Rule Set group of a rule", () => {
    expect(ruleGroup(942100)).toBe("sqli")
    expect(ruleGroup(941110)).toBe("xss")
    expect(ruleGroup(949110)).toBe("anomaly")
    expect(ruleGroup(980170)).toBe("anomaly")
    expect(ruleGroup(1001)).toBe("custom")
  })
})

describe("topRules", () => {
  it("counts the rules of the events, most matched first, scoring rules last", () => {
    const records = [
      event("blocked", [[942100, "SQL Injection Attack Detected via libinjection"], [949110, "Inbound Anomaly Score Exceeded"]]),
      event("blocked", [[942100, "SQL Injection Attack Detected via libinjection"], [949110, "Inbound Anomaly Score Exceeded"]]),
      event("detected", [[941100, "XSS Attack Detected via libinjection"]]),
    ]
    expect(topRules(records)).toEqual([
      { id: 942100, msg: "SQL Injection Attack Detected via libinjection", group: "sqli", count: 2 },
      { id: 941100, msg: "XSS Attack Detected via libinjection", group: "xss", count: 1 },
      { id: 949110, msg: "Inbound Anomaly Score Exceeded", group: "anomaly", count: 2 },
    ])
  })
})

describe("useWafEventsStore", () => {
  beforeEach(() => {
    vi.clearAllMocks()
    useWafEventsStore.setState({ records: [], nextCursor: null, loading: false, error: null, filters: DEFAULT_WAF_FILTERS })
  })

  it("searches, then loads the next page", async () => {
    vi.mocked(api.searchLogs)
      .mockResolvedValueOnce({ records: [event("blocked", [[942100, "x"]])], next_cursor: "c1", scanned: {} as never })
      .mockResolvedValueOnce({ records: [event("detected", [[941100, "y"]])], next_cursor: null, scanned: {} as never })
    await useWafEventsStore.getState().search()
    await useWafEventsStore.getState().loadMore()
    const s = useWafEventsStore.getState()
    expect(s.records.map((r) => r.waf?.verdict)).toEqual(["blocked", "detected"])
    expect(s.nextCursor).toBeNull()
    expect(vi.mocked(api.searchLogs).mock.calls[1][0].get("cursor")).toBe("c1")
  })

  it("pages the search made, not the form edited since", async () => {
    vi.useFakeTimers()
    try {
      vi.setSystemTime(new Date("2026-12-23T12:00:00.000Z"))
      vi.mocked(api.searchLogs).mockResolvedValue({ records: [], next_cursor: "c1", scanned: {} as never })
      useWafEventsStore.getState().setFilters({ client_ip: "192.0.2.1", range: "7d" })
      await useWafEventsStore.getState().search()
      vi.advanceTimersByTime(60_000)
      useWafEventsStore.getState().setFilters({ client_ip: "192.0.2.2" })
      await useWafEventsStore.getState().loadMore()
      const [first, second] = vi.mocked(api.searchLogs).mock.calls.map((c) => c[0])
      expect(second.get("client_ip")).toBe("192.0.2.1")
      expect(second.get("from")).toBe(first.get("from"))
      expect(second.get("to")).toBe(first.get("to"))
    } finally {
      vi.useRealTimers()
    }
  })

  it("keeps the error to show it", async () => {
    vi.mocked(api.searchLogs).mockRejectedValue(new Error("no log engine"))
    await useWafEventsStore.getState().search()
    expect(useWafEventsStore.getState().error).toBe("no log engine")
  })
})
