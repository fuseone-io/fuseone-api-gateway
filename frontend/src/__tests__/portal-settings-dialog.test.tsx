// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"
import { toast } from "sonner"
import { PortalSettingsDialog } from "@/components/apis/portal-settings-dialog"
import { api } from "@/lib/api-client"

vi.mock("@/lib/api-client", () => ({
  api: { getPortalSettings: vi.fn(), updatePortalSettings: vi.fn(), listResource: vi.fn() },
}))
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string, values?: Record<string, unknown>) =>
    values ? `${key} ${JSON.stringify(values)}` : key,
}))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

const settings = {
  portal_visible: true,
  portal_categories: ["orders"],
  openapi_spec: "spec",
  plans: ["silver"],
}

function groups(...list: { id: string; desc?: string }[]) {
  return { total: list.length, list: list.map((g) => ({ key: `/apisix/consumer_groups/${g.id}`, value: g })) }
}

function open(current: object = settings, available = groups({ id: "gold", desc: "Gold" }, { id: "silver" })) {
  vi.mocked(api.getPortalSettings).mockResolvedValue(current as never)
  vi.mocked(api.listResource).mockResolvedValue(available as never)
  const onOpenChange = vi.fn()
  render(<PortalSettingsDialog apiId="a1" open onOpenChange={onOpenChange} />)
  return onOpenChange
}

describe("portal settings dialog", () => {
  it("lists the plans to offer, checked as the API offers them", async () => {
    open()
    const gold = await screen.findByRole("checkbox", { name: /Gold/ })
    expect(gold.getAttribute("aria-checked")).toBe("false")
    expect(screen.getByRole("checkbox", { name: /silver/ }).getAttribute("aria-checked")).toBe("true")
    expect(api.listResource).toHaveBeenCalledWith("consumer-groups")
  })

  it("saves the plans in the order chosen, with the other settings", async () => {
    const onOpenChange = open()
    vi.mocked(api.updatePortalSettings).mockResolvedValue(undefined as never)
    fireEvent.click(await screen.findByRole("checkbox", { name: /Gold/ }))
    fireEvent.click(screen.getByRole("button", { name: "savePortalSettings" }))
    await waitFor(() =>
      expect(api.updatePortalSettings).toHaveBeenCalledWith("a1", {
        portal_visible: true,
        portal_categories: ["orders"],
        openapi_spec: "spec",
        plans: ["silver", "gold"],
      }),
    )
    await waitFor(() => expect(onOpenChange).toHaveBeenCalledWith(false))
    expect(toast.success).toHaveBeenCalledWith("toasts.portalUpdated")
  })

  it("takes a plan off the offer", async () => {
    open()
    vi.mocked(api.updatePortalSettings).mockResolvedValue(undefined as never)
    fireEvent.click(await screen.findByRole("checkbox", { name: /silver/ }))
    fireEvent.click(screen.getByRole("button", { name: "savePortalSettings" }))
    await waitFor(() =>
      expect(api.updatePortalSettings).toHaveBeenCalledWith("a1", expect.objectContaining({ plans: [] })),
    )
  })

  it("keeps an offered plan this environment does not have", async () => {
    open({ ...settings, plans: ["bronze"] }, groups({ id: "gold" }))
    const bronze = await screen.findByRole("checkbox", { name: /bronze/ })
    expect(bronze.getAttribute("aria-checked")).toBe("true")
    expect(screen.getByText("planMissingHere")).toBeTruthy()
    vi.mocked(api.updatePortalSettings).mockResolvedValue(undefined as never)
    fireEvent.click(screen.getByRole("button", { name: "savePortalSettings" }))
    await waitFor(() =>
      expect(api.updatePortalSettings).toHaveBeenCalledWith("a1", expect.objectContaining({ plans: ["bronze"] })),
    )
  })

  it("says when there is no plan to offer", async () => {
    open({ ...settings, plans: [] }, groups())
    expect(await screen.findByText("noPlansToOffer")).toBeTruthy()
  })

  it("does not save settings it could not read", async () => {
    vi.mocked(api.getPortalSettings).mockRejectedValue(new Error("boom"))
    vi.mocked(api.listResource).mockResolvedValue(groups({ id: "gold" }) as never)
    render(<PortalSettingsDialog apiId="a1" open onOpenChange={vi.fn()} />)
    expect(await screen.findByText("portalLoadFailed")).toBeTruthy()
    const save = screen.getByRole("button", { name: "savePortalSettings" }) as HTMLButtonElement
    expect(save.disabled).toBe(true)
    fireEvent.click(save)
    expect(api.updatePortalSettings).not.toHaveBeenCalled()
  })

  it("shows why the backend refused the plans, and stays open", async () => {
    const onOpenChange = open()
    vi.mocked(api.updatePortalSettings).mockRejectedValue(new Error("plan gold does not exist in prod"))
    fireEvent.click(await screen.findByRole("checkbox", { name: /Gold/ }))
    fireEvent.click(screen.getByRole("button", { name: "savePortalSettings" }))
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("plan gold does not exist in prod"))
    expect(onOpenChange).not.toHaveBeenCalledWith(false)
  })
})
