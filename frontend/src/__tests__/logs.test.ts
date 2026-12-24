// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { DEFAULT_FILTERS, formatBytes, logsQuery, statusTone } from "@/lib/logs"

const NOW = Date.parse("2026-12-22T10:00:00Z")

describe("logsQuery", () => {
  it("turns the range into from and leaves empty filters out", () => {
    const q = logsQuery(DEFAULT_FILTERS, NOW)
    expect(q.get("from")).toBe("2026-12-22T09:00:00.000Z")
    // both ends from one instant: the log store checks the width
    expect(q.get("to")).toBe("2026-12-22T10:00:00.000Z")
    expect([...q.keys()].sort()).toEqual(["from", "limit", "to"])
    expect(q.get("limit")).toBe("100")
  })

  it("passes the filters, trimmed, and the cursor", () => {
    const q = logsQuery(
      { ...DEFAULT_FILTERS, range: "7d", route_id: " orders ", status: "5xx", trace_id: "ABC", q: "/pay" },
      NOW,
      "123.01X",
    )
    expect(q.get("from")).toBe("2026-12-15T10:00:00.000Z")
    expect(q.get("route_id")).toBe("orders")
    expect(q.get("status")).toBe("5xx")
    expect(q.get("trace_id")).toBe("abc")
    expect(q.get("q")).toBe("/pay")
    expect(q.get("cursor")).toBe("123.01X")
  })

  it("asks for the requests whose callouts had an outcome", () => {
    expect(logsQuery({ ...DEFAULT_FILTERS, callout: "rejected" }, NOW).get("callout")).toBe("rejected")
    expect(logsQuery(DEFAULT_FILTERS, NOW).has("callout")).toBe(false)
  })
})

describe("statusTone", () => {
  it("colours by class", () => {
    expect(statusTone(200)).toBe("success")
    expect(statusTone(301)).toBe("info")
    expect(statusTone(404)).toBe("warning")
    expect(statusTone(503)).toBe("error")
    expect(statusTone(1)).toBe("error")
  })
})

describe("formatBytes", () => {
  it("scales", () => {
    expect(formatBytes(512)).toBe("512 B")
    expect(formatBytes(2048)).toBe("2.0 KB")
    expect(formatBytes(3 * 1024 * 1024)).toBe("3.0 MB")
  })
})
