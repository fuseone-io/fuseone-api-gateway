// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest"
import ApiSubscriptionsPage from "@/app/(dashboard)/apis/[id]/subscriptions/page"
import { api } from "@/lib/api-client"
import type { Subscription } from "@/types/subscription"

vi.mock("@/lib/api-client", () => ({
  api: { listSubscriptions: vi.fn(), listResource: vi.fn() },
}))
vi.mock("next/navigation", () => ({ useParams: () => ({ id: "a1" }) }))
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string, values?: Record<string, unknown>) =>
    values ? `${key} ${JSON.stringify(values)}` : key,
}))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn(), warning: vi.fn() } }))

// jsdom has no layout: the select's list scrolls and captures the pointer.
beforeAll(() => {
  Element.prototype.scrollIntoView = vi.fn()
  Element.prototype.hasPointerCapture = vi.fn(() => false)
  Element.prototype.releasePointerCapture = vi.fn()
})

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

const base: Subscription = {
  id: "s1",
  consumer_username: "ops-app",
  api_definition_id: "a1",
  plan_id: "gold",
  origin: "console",
  status: "active",
  requested_at: "2026-12-29T10:00:00Z",
  notes: "",
  created_at: "2026-12-29T10:00:00Z",
  updated_at: "2026-12-29T10:00:00Z",
}

function list(values: object[]) {
  return { total: values.length, list: values.map((value, i) => ({ key: String(i), value })) }
}

function show(subs: Subscription[]) {
  vi.mocked(api.listSubscriptions).mockResolvedValue(subs)
  vi.mocked(api.listResource).mockImplementation(async (resource: string) =>
    (resource === "consumer-groups"
      ? list([{ id: "gold", desc: "Gold plan" }, { id: "silver" }])
      : list([
          { username: "ops-app" },
          { username: "dev-s2", labels: { _fuseone_subscription: "s2" } },
          { username: "billing" },
        ])) as never,
  )
  render(<ApiSubscriptionsPage />)
}

describe("API subscriptions page", () => {
  it("names each plan, and tells the developer portal's subscriptions apart", async () => {
    show([base, { ...base, id: "s2", consumer_username: "dev-s2", origin: "portal", plan_id: "silver" }])
    const rows = await screen.findAllByRole("row")
    const console = rows.find((r) => within(r).queryByText("ops-app"))!
    const portal = rows.find((r) => within(r).queryByText("dev-s2"))!
    await waitFor(() => expect(within(console).getByText("Gold plan")).toBeTruthy())
    expect(within(portal).getByText("silver")).toBeTruthy()
    expect(within(portal).getByText("detail.subscriptions.fromPortal")).toBeTruthy()
    expect(within(console).queryByText("detail.subscriptions.fromPortal")).toBeNull()
  })

  it("shows the plan's id when its group cannot be read", async () => {
    vi.mocked(api.listSubscriptions).mockResolvedValue([base])
    vi.mocked(api.listResource).mockRejectedValue(new Error("down"))
    render(<ApiSubscriptionsPage />)
    expect(await screen.findByText("gold")).toBeTruthy()
  })

  it("does not offer the developer portal's applications to subscribe from the console", async () => {
    show([])
    fireEvent.click(await screen.findByRole("button", { name: /detail.subscriptions.addSubscriber/ }))
    const dialog = await screen.findByRole("dialog")
    await waitFor(() => expect(api.listResource).toHaveBeenCalledWith("consumers"))
    fireEvent.click(within(dialog).getAllByRole("combobox")[0])
    const options = (await screen.findAllByRole("option")).map((o) => o.textContent)
    expect(options).toEqual(["ops-app", "billing"])
  })
})
