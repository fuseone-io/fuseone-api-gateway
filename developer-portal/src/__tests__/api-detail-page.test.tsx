// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { Suspense } from "react"
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"
import { toast } from "sonner"
import ApiDetailPage from "@/app/(public)/apis/[id]/page"
import { ApiError, portalApi, type PortalApiDetail } from "@/lib/api-client"

const push = vi.fn()
vi.mock("next/navigation", () => ({ useRouter: () => ({ push }) }))
vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return { ...actual, portalApi: { getAPI: vi.fn(), subscribe: vi.fn() } }
})
const auth = { isAuthenticated: true }
vi.mock("@/stores/auth-store", () => ({ useAuthStore: () => auth }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

afterEach(() => {
  cleanup()
  vi.clearAllMocks()
  auth.isAuthenticated = true
})

const detail: PortalApiDetail = {
  id: "a1",
  name: "Orders",
  description: "Orders API",
  version: "v1",
  lifecycle_status: "active",
  categories: ["commerce"],
  has_openapi_spec: true,
  plan_count: 2,
  created_at: "2026-12-29T10:00:00Z",
  plans: [
    { id: "gold", name: "gold", description: "", rate_limit: 10, quota_day: 0, quota_month: 50000 },
    { id: "silver", name: "silver", description: "", rate_limit: 0, quota_day: 1000, quota_month: 0 },
  ],
}

async function open(api: PortalApiDetail = detail) {
  vi.mocked(portalApi.getAPI).mockResolvedValue(api)
  await act(async () => {
    render(
      <Suspense fallback={null}>
        <ApiDetailPage params={Promise.resolve({ id: "a1" })} />
      </Suspense>,
    )
  })
  return screen.findByRole("heading", { name: "Orders" })
}

function plan(name: string) {
  return screen.getByRole("heading", { name }).closest("[data-plan]") as HTMLElement
}

describe("API page", () => {
  it("shows the API's plans, in its order, with their limits", async () => {
    await open()
    const names = screen.getAllByRole("heading", { level: 3 }).map((h) => h.textContent)
    expect(names).toEqual(["gold", "silver"])
    expect(within(plan("gold")).getByText("10 requests/sec")).toBeTruthy()
    expect(within(plan("gold")).getByText(`${(50000).toLocaleString()} requests/month`)).toBeTruthy()
    expect(within(plan("silver")).getByText(`${(1000).toLocaleString()} requests/day`)).toBeTruthy()
    expect(screen.queryByText("Popular")).toBeNull()
    expect(screen.getByText("active")).toBeTruthy()
    expect(screen.getByRole("link", { name: /View Docs/ }).getAttribute("href")).toBe("/apis/a1/docs")
  })

  it("does not promise unlimited access when the summary cannot represent a limit", async () => {
    // A limit-count window of one hour populates none of the three fields.
    const hourly = { ...detail.plans[0], rate_limit: 0, quota_day: 0, quota_month: 0 }
    await open({ ...detail, plans: [hourly] })
    expect(within(plan("gold")).queryAllByText(/unlimited/i)).toHaveLength(0)
    fireEvent.click(within(plan("gold")).getByRole("button", { name: "Subscribe" }))
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).queryAllByText(/unlimited/i)).toHaveLength(0)
    expect(within(dialog).getAllByText("Not specified")).toHaveLength(3)
  })

  it("subscribes with the chosen plan and says it awaits approval", async () => {
    await open()
    vi.mocked(portalApi.subscribe).mockResolvedValue({ id: "s1", status: "pending" } as never)
    fireEvent.click(within(plan("silver")).getByRole("button", { name: "Subscribe" }))
    const dialog = await screen.findByRole("dialog")
    fireEvent.click(within(dialog).getByRole("button", { name: /Confirm/ }))
    await waitFor(() => expect(portalApi.subscribe).toHaveBeenCalledWith("a1", { plan_id: "silver" }))
    expect(toast.success).toHaveBeenCalledWith(expect.stringMatching(/awaits approval/))
    expect(push).toHaveBeenCalledWith("/subscriptions")
  })

  it("shows why a subscription was refused", async () => {
    await open()
    vi.mocked(portalApi.subscribe).mockRejectedValue(
      new ApiError(409, "Conflict", { error: { message: "you already have a subscription to this API" } }),
    )
    fireEvent.click(within(plan("gold")).getByRole("button", { name: "Subscribe" }))
    fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: /Confirm/ }))
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("you already have a subscription to this API"))
    expect(push).not.toHaveBeenCalled()
  })

  it("asks to sign in before subscribing", async () => {
    auth.isAuthenticated = false
    await open()
    fireEvent.click(within(plan("gold")).getByRole("button", { name: "Subscribe" }))
    expect(push).toHaveBeenCalledWith("/login?returnUrl=/apis/a1")
    expect(screen.queryByRole("dialog")).toBeNull()
  })

  it("says when the API offers no plan yet", async () => {
    await open({ ...detail, plans: [], plan_count: 0 })
    expect(screen.getByText(/No plans are currently available/)).toBeTruthy()
  })
})
