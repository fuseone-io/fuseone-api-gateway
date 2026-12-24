// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, render, waitFor } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import WafPage from "@/app/(dashboard)/waf/page"
import { WafEvents } from "@/components/waf/waf-events"
import { api } from "@/lib/api-client"
import { DEFAULT_WAF_FILTERS } from "@/lib/waf-events"
import { useLogsStore } from "@/stores/logs-store"
import { useWafEventsStore } from "@/stores/waf-events-store"
import { useWafProfileStore } from "@/stores/waf-profile-store"
import type { LogRecord } from "@/types/logs"

vi.mock("@/lib/api-client", () => ({
  api: {
    searchLogs: vi.fn(), getCurrentLogEngine: vi.fn(), listResource: vi.fn(),
    listWafProfiles: vi.fn(), createWafProfile: vi.fn(),
    saveWafProfile: vi.fn(), deleteWafProfile: vi.fn(),
  },
}))
vi.mock("next-intl", () => ({
  useLocale: () => "en",
  useTranslations: () => (key: string) => key,
}))

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
  useLogsStore.setState({ configured: null })
  useWafEventsStore.setState({ filters: DEFAULT_WAF_FILTERS, records: [], nextCursor: null })
  useWafProfileStore.setState({ profiles: [], routes: [], services: [], loading: false })
})

it("removes both events with the same ID after filtering", async () => {
  const event = (id: string, profile: string): LogRecord => ({
    id, time: "2026-12-22T10:00:00Z", kind: "http", status: 200, uri: "/orders", method: "GET",
    route_id: "orders", service_id: null, consumer: null, host: "example.com",
    client_ip: "192.0.2.10", protocol: "HTTP/1.1", upstream_addr: null, upstream_status: 200,
    latency_ms: 1, upstream_latency_ms: null, request_bytes: 0, response_bytes: 0,
    user_agent: null, trace_id: null, span_id: null,
    waf: { profile, verdict: "detected", rules: [] },
  })
  const shared = "01KDN9JG40ZR3HAX11PAFSMBMM"
  const other = event("01KDN9JG40ZR3HAX11PAFSMBMA", "third")
  const all = [event(shared, "first"), event(shared, "second"), other]
  const scanned = { hours: 1, files: 1, row_groups: 1, row_groups_skipped: 0, rows: 3 }
  vi.mocked(api.getCurrentLogEngine).mockResolvedValue({ environment_id: "e", engine: "logstore", configured: true })
  vi.mocked(api.searchLogs)
    .mockResolvedValueOnce({ records: all, next_cursor: null, scanned })
    .mockResolvedValueOnce({ records: [other], next_cursor: null, scanned })
  const { container } = render(<WafEvents />)
  const rows = () => Array.from(container.querySelectorAll("tbody tr"), (r) => r.children[2]?.textContent)
  await waitFor(() => expect(rows()).toEqual(["first", "second", "third"]))
  await act(async () => {
    useWafEventsStore.getState().setFilters({ profile: "third" })
    await useWafEventsStore.getState().search()
  })
  expect(useWafEventsStore.getState().records).toEqual([other])
  expect(rows()).toEqual(["third"])
})

it("displays the name of each target when a route and service share an ID", async () => {
  vi.mocked(api.listWafProfiles).mockResolvedValue({
    list: [{ id: "p", routes: ["1"], services: ["1"] }], total: 1,
  })
  vi.mocked(api.listResource).mockImplementation(async (kind: string) => ({
    list: [{ key: "/apisix/" + kind + "/1", value: { id: "1", name: kind === "routes" ? "Orders" : "Shop" } }],
    total: 1,
  }))
  const { container } = render(<WafPage />)
  await waitFor(() => expect(container.querySelector("tbody")).toHaveTextContent("Shop"))
  expect(container.querySelector("tbody")).toHaveTextContent("Orders")
})

it("keeps a created profile when the initial list arrives last", async () => {
  let finish!: () => void
  vi.mocked(api.listWafProfiles).mockImplementation(() =>
    new Promise((resolve) => { finish = () => resolve({ list: [{ id: "old" }], total: 1 }) }))
  vi.mocked(api.listResource).mockResolvedValue({ list: [], total: 0 })
  vi.mocked(api.createWafProfile).mockResolvedValue({ id: "new" })
  const before = useWafProfileStore.getState().fetchAll()
  await useWafProfileStore.getState().createProfile({ id: "new" })
  finish()
  await before
  expect(useWafProfileStore.getState().profiles.map((p) => p.id).sort()).toEqual(["new", "old"])
})

it("keeps saves and deletions while the catalogs load", async () => {
  const initial = [{ id: "one" }, { id: "two" }]
  useWafProfileStore.setState({ profiles: initial })
  vi.mocked(api.listWafProfiles).mockResolvedValue({ list: initial, total: 2 })
  let finish!: () => void
  vi.mocked(api.listResource).mockImplementation(async (kind) => {
    if (kind === "routes") await new Promise<void>((resolve) => { finish = resolve })
    return { list: [], total: 0 }
  })
  vi.mocked(api.saveWafProfile).mockImplementation(async (p) => p)
  const before = useWafProfileStore.getState().fetchAll()
  await useWafProfileStore.getState().saveProfile({ id: "one", name: "Updated" })
  await useWafProfileStore.getState().deleteProfile("two")
  finish()
  await before
  expect(useWafProfileStore.getState().profiles).toEqual([{ id: "one", name: "Updated" }])
})
