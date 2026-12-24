// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import LogsPage from "@/app/(dashboard)/logs/page"
import { CalloutEvents } from "@/components/logs/callout-events"
import { api } from "@/lib/api-client"
import { DEFAULT_FILTERS } from "@/lib/logs"
import { useLogsStore } from "@/stores/logs-store"
import type { CalloutEvent, LogRecord } from "@/types/logs"

vi.mock("@/lib/api-client", () => ({
  api: { searchLogs: vi.fn(), getCurrentLogEngine: vi.fn() },
}))
vi.mock("next-intl", () => ({
  useLocale: () => "en",
  useTranslations: () => (key: string, values?: Record<string, unknown>) =>
    values ? `${key} ${JSON.stringify(values)}` : key,
}))

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
  useLogsStore.setState({ configured: null, filters: DEFAULT_FILTERS, records: [], nextCursor: null, scanned: null })
})

const rejected: CalloutEvent = {
  event: "rejected",
  url: "https://risk.internal/check?<omitted>",
  duration_ms: 12.5,
  status: 200,
  rejected_with: 403,
  body: '{"decision": "deny", "code": "0014"}',
}
const swallowed: CalloutEvent = {
  event: "failed_ignored",
  url: "https://audit.internal/x",
  duration_ms: 100.2,
  error: "operation timed out",
  timeout: true,
  swallowed_by: "ignore_timeouts",
}

it("says what each call did, and why a client was refused", () => {
  render(<CalloutEvents events={[rejected, swallowed]} />)
  const [first, second] = screen.getAllByRole("listitem")
  const a = within(first)
  expect(a.getByText("callouts.outcome.rejected")).toBeTruthy()
  expect(a.getByText("https://risk.internal/check?<omitted>")).toBeTruthy()
  expect(a.getByText('{"decision": "deny", "code": "0014"}')).toBeTruthy()
  expect(first.textContent).toContain("403")
  expect(first.textContent).toContain("200")
  const b = within(second)
  expect(b.getByText("callouts.outcome.failed_ignored")).toBeTruthy()
  expect(b.getByText("operation timed out")).toBeTruthy()
  expect(second.textContent).toContain("ignore_timeouts")
  expect(second.textContent).toContain("callouts.timeout")
})

it("shows a request's callouts in its detail, and filters by outcome", async () => {
  const rec = {
    id: "01KDN9JG40ZR3HAX11PAFSMBMM",
    time: "2026-12-22T10:00:00.000001Z",
    kind: "http",
    status: 403,
    latency_ms: 13,
    method: "GET",
    uri: "/pay",
    client_ip: "1.2.3.4",
    callouts: [rejected],
  } as unknown as LogRecord
  const scanned = { hours: 1, files: 1, row_groups: 1, row_groups_skipped: 0, rows: 1 }
  vi.mocked(api.getCurrentLogEngine).mockResolvedValue({ environment_id: "e", engine: "logstore", configured: true })
  vi.mocked(api.searchLogs).mockResolvedValue({ records: [rec], next_cursor: null, scanned })
  const { container } = render(<LogsPage />)
  await waitFor(() => expect(container.querySelectorAll("tbody tr").length).toBe(1))
  fireEvent.click(container.querySelector("tbody tr")!)
  await waitFor(() => expect(screen.getByText('{"decision": "deny", "code": "0014"}')).toBeTruthy())

  useLogsStore.getState().setFilters({ callout: "events" })
  await useLogsStore.getState().search()
  expect(vi.mocked(api.searchLogs).mock.lastCall?.[0].get("callout")).toBe("events")
})
