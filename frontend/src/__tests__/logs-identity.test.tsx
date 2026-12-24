// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, render, waitFor } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import LogsPage from "@/app/(dashboard)/logs/page"
import { api } from "@/lib/api-client"
import { DEFAULT_FILTERS, PAGE_SIZE } from "@/lib/logs"
import { useLogsStore } from "@/stores/logs-store"
import type { LogRecord } from "@/types/logs"

vi.mock("@/lib/api-client", () => ({
  api: { searchLogs: vi.fn(), getCurrentLogEngine: vi.fn() },
}))
vi.mock("next-intl", () => ({
  useLocale: () => "en",
  useTranslations: () => (key: string) => key,
}))

const id = "01KDN9JG40ZR3HAX11PAFSMBMM"
const token = "1797933600000001000." + id + ".9f330ffceeddbbaa"
const rec = (id: string, status: number): LogRecord =>
  ({ id, time: "2026-12-22T10:00:00.000001Z", kind: "http", status, latency_ms: 1, method: "GET", uri: "/x" }) as LogRecord

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
  useLogsStore.setState({ configured: null, filters: DEFAULT_FILTERS, records: [], nextCursor: null, scanned: null })
})

it.each([false, true])("removes both variants of an ID on filter change (split across pages = %s)", async (split) => {
  const other = rec("01KDN9JG40ZR3HAX11PAFSMBMA", 404)
  const prefix = split ? Array.from({ length: PAGE_SIZE - 1 }, (_, i) => rec("newer-" + i, 201)) : []
  const all = [...prefix, rec(id, 200), rec(id, 503), other]
  const scanned = { hours: 1, files: 1, row_groups: 1, row_groups_skipped: 0, rows: all.length }
  vi.mocked(api.getCurrentLogEngine).mockResolvedValue({ environment_id: "e", engine: "logstore", configured: true })
  const search = vi.mocked(api.searchLogs)
  search.mockResolvedValueOnce({ records: all.slice(0, PAGE_SIZE), next_cursor: split ? token : null, scanned })
  if (split) search.mockResolvedValueOnce({ records: all.slice(PAGE_SIZE), next_cursor: null, scanned })
  search.mockResolvedValueOnce({ records: [other], next_cursor: null, scanned })

  const { container } = render(<LogsPage />)
  const statuses = () => Array.from(container.querySelectorAll("tbody tr"), (r) => r.children[1]?.textContent)
  await waitFor(() => expect(statuses().length).toBe(Math.min(PAGE_SIZE, all.length)))
  if (split) {
    await act(async () => useLogsStore.getState().loadMore())
    expect(search.mock.calls[1][0].get("cursor")).toBe(token)
  }
  expect(statuses().slice(-3)).toEqual(["200", "503", "404"])
  await act(async () => {
    useLogsStore.getState().setFilters({ status: "4xx" })
    await useLogsStore.getState().search()
  })
  expect(search.mock.lastCall?.[0].get("status")).toBe("4xx")
  expect(useLogsStore.getState().records).toEqual([other])
  expect(statuses()).toEqual(["404"])
})
