// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, render, waitFor } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import WafPage from "@/app/(dashboard)/waf/page"
import { WafEvents } from "@/components/waf/waf-events"
import { api } from "@/lib/api-client"
import { setActiveEnvironmentId } from "@/lib/active-environment"
import { PAGE_SIZE } from "@/lib/logs"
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

it.each([false, true])("removes both events with the same ID after filtering (split = %s)", async (split) => {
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
  const prefix = split ? Array.from({ length: PAGE_SIZE - 1 }, (_, i) => event("newer-" + i, "first")) : []
  const all = [...prefix, event(shared, "first"), event(shared, "second"), other]
  const scanned = { hours: 1, files: 1, row_groups: 1, row_groups_skipped: 0, rows: all.length }
  vi.mocked(api.getCurrentLogEngine).mockResolvedValue({ environment_id: "e", engine: "logstore", configured: true })
  const search = vi.mocked(api.searchLogs)
  search.mockResolvedValueOnce({ records: all.slice(0, PAGE_SIZE), next_cursor: split ? "page2" : null, scanned })
  if (split) search.mockResolvedValueOnce({ records: all.slice(PAGE_SIZE), next_cursor: null, scanned })
  search.mockResolvedValueOnce({ records: [other], next_cursor: null, scanned })
  const { container } = render(<WafEvents />)
  const rows = () => Array.from(container.querySelectorAll("tbody tr"), (r) => r.children[2]?.textContent)
  await waitFor(() => expect(rows()).toHaveLength(Math.min(PAGE_SIZE, all.length)))
  if (split) {
    await act(async () => useWafEventsStore.getState().loadMore())
    expect(search.mock.calls[1][0].get("cursor")).toBe("page2")
  }
  expect(rows().slice(-3)).toEqual(["first", "second", "third"])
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

function delayedProfiles(id: string) {
  let finish!: () => void
  vi.mocked(api.listWafProfiles).mockImplementationOnce(() =>
    new Promise((resolve) => { finish = () => resolve({ list: [{ id }], total: 1 }) }))
  vi.mocked(api.listResource).mockResolvedValue({ list: [], total: 0 })
  const done = useWafProfileStore.getState().fetchAll()
  return async () => {
    finish()
    await done
  }
}

it.each([false, true])("keeps edits with two overlapping catalog reads, older first = %s", async (olderFirst) => {
  const state = useWafProfileStore.getState
  const old = delayedProfiles("obsolete")
  const current = delayedProfiles("current")
  if (olderFirst) {
    await old()
    expect(state().loading).toBe(true)
  }
  vi.mocked(api.createWafProfile).mockResolvedValue({ id: "added" })
  await state().createProfile({ id: "added" })
  await current()
  if (!olderFirst) await old()
  expect(state().profiles).toEqual([{ id: "current" }, { id: "added" }])
  expect(state().loading).toBe(false)
})

it("drops pending profile edits when the environment changes", async () => {
  const state = useWafProfileStore.getState
  setActiveEnvironmentId("first")
  try {
    const first = delayedProfiles("initial")
    vi.mocked(api.createWafProfile).mockResolvedValue({ id: "created" })
    await state().createProfile({ id: "created" })
    setActiveEnvironmentId("second")
    expect(state().profiles).toEqual([])
    const second = delayedProfiles("current")
    await first()
    expect(state().loading).toBe(true)
    await second()
    expect(state().profiles).toEqual([{ id: "current" }])
  } finally {
    setActiveEnvironmentId(null)
  }
})

it("keeps the final write for a profile deleted and recreated while reading", async () => {
  const done = delayedProfiles("orders")
  const state = useWafProfileStore.getState
  await state().deleteProfile("orders")
  vi.mocked(api.createWafProfile).mockResolvedValue({ id: "orders", name: "new" })
  await state().createProfile({ id: "orders", name: "new" })
  vi.mocked(api.saveWafProfile).mockImplementation(async (p) => p)
  await state().saveProfile({ id: "orders", name: "latest" })
  await done()
  expect(state().profiles).toEqual([{ id: "orders", name: "latest" }])
})
