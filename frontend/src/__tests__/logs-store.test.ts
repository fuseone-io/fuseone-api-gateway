// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, it, vi } from "vitest"

vi.mock("@/lib/api-client", () => ({
  api: { searchLogs: vi.fn(), getCurrentLogEngine: vi.fn() },
}))

import { api } from "@/lib/api-client"
import { DEFAULT_FILTERS } from "@/lib/logs"
import { useLogsStore } from "@/stores/logs-store"
import type { LogRecord } from "@/types/logs"

const rec = (id: string): LogRecord =>
  ({ id, time: "2026-12-22T10:00:00.000Z", kind: "http", status: 200 }) as LogRecord
const scanned = { hours: 1, files: 1, row_groups: 1, row_groups_skipped: 0, rows: 2 }

describe("useLogsStore", () => {
  beforeEach(() => {
    vi.mocked(api.searchLogs).mockReset()
    vi.mocked(api.getCurrentLogEngine).mockReset()
    useLogsStore.setState({ filters: DEFAULT_FILTERS, records: [], nextCursor: null, error: null, configured: null })
  })

  it("searches with the filters, then pages with the cursor", async () => {
    vi.mocked(api.searchLogs)
      .mockResolvedValueOnce({ records: [rec("b"), rec("a")], next_cursor: "1.A", scanned })
      .mockResolvedValueOnce({ records: [rec("z")], next_cursor: null, scanned })
    useLogsStore.getState().setFilters({ route_id: "orders", status: "5xx" })
    await useLogsStore.getState().search()
    const first = vi.mocked(api.searchLogs).mock.calls[0][0]
    expect(first.get("route_id")).toBe("orders")
    expect(first.get("status")).toBe("5xx")
    expect(first.has("cursor")).toBe(false)
    expect(useLogsStore.getState().records.map((r) => r.id)).toEqual(["b", "a"])

    await useLogsStore.getState().loadMore()
    expect(vi.mocked(api.searchLogs).mock.calls[1][0].get("cursor")).toBe("1.A")
    expect(useLogsStore.getState().records.map((r) => r.id)).toEqual(["b", "a", "z"])
    expect(useLogsStore.getState().nextCursor).toBeNull()

    // No next page: nothing asked.
    await useLogsStore.getState().loadMore()
    expect(api.searchLogs).toHaveBeenCalledTimes(2)
  })

  it("keeps the engine's error to show it", async () => {
    vi.mocked(api.searchLogs).mockRejectedValueOnce(new Error("bad status \"x\""))
    await useLogsStore.getState().search()
    expect(useLogsStore.getState().error).toBe('bad status "x"')
    expect(useLogsStore.getState().loading).toBe(false)
  })

  it("knows whether the environment has a log engine", async () => {
    vi.mocked(api.getCurrentLogEngine).mockResolvedValueOnce({
      environment_id: "e",
      engine: "none",
      configured: false,
    })
    await useLogsStore.getState().checkEngine()
    expect(useLogsStore.getState().configured).toBe(false)
  })
})
