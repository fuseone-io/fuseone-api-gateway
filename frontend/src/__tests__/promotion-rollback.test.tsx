// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"
import PromotionsPage from "@/app/(dashboard)/promotions/page"
import { api } from "@/lib/api-client"
import { rollbackAvailability } from "@/lib/promotions"
import type { PromotionRequest } from "@/types/promotion"

vi.mock("@/lib/api-client", () => ({
  api: { listPromotions: vi.fn(), listEnvironments: vi.fn(), rollbackPromotion: vi.fn() },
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

const deployed: PromotionRequest = {
  id: "p1",
  api_definition_id: "a1",
  source_env_id: "staging",
  target_env_id: "production",
  status: "deployed",
  definition_snapshot: {},
  requested_by: "u1",
  review_comment: "",
  requested_at: "2026-12-20T10:00:00Z",
  deployed_at: "2026-12-20T11:00:00Z",
  target_previous: "snapshot",
}

describe("rollbackAvailability", () => {
  it("allows a deployed promotion whose previous deployment is kept", () => {
    expect(rollbackAvailability(deployed)).toEqual({ available: true })
  })
  it("explains why a deployed promotion cannot be rolled back", () => {
    expect(rollbackAvailability({ ...deployed, target_previous: "none" })).toEqual({ available: false, reason: "rollbackFirstDeployment" })
    expect(rollbackAvailability({ ...deployed, target_previous: null })).toEqual({ available: false, reason: "rollbackNotRecorded" })
    expect(rollbackAvailability({ ...deployed, target_previous: undefined })).toEqual({ available: false, reason: "rollbackNotRecorded" })
  })
  it("offers nothing for a promotion that is not deployed", () => {
    for (const status of ["pending", "approved", "rejected", "failed", "rolled_back"] as const) {
      expect(rollbackAvailability({ ...deployed, status })).toBeNull()
    }
  })
})

describe("promotions page", () => {
  async function openDeployed(promo: PromotionRequest) {
    vi.mocked(api.listEnvironments).mockResolvedValue([])
    vi.mocked(api.listPromotions).mockResolvedValue([promo])
    render(<PromotionsPage />)
    fireEvent.click(await screen.findByText("statusDeployed"))
    return screen.getByRole("dialog")
  }

  it("rolls a deployed promotion back after a confirmation", async () => {
    vi.mocked(api.rollbackPromotion).mockResolvedValue({ ...deployed, status: "rolled_back", rolled_back_at: "2026-12-21T09:00:00Z" })
    const dialog = await openDeployed(deployed)
    fireEvent.click(within(dialog).getByRole("button", { name: /rollback/ }))
    // nothing happens before the confirmation
    expect(api.rollbackPromotion).not.toHaveBeenCalled()
    const confirm = await screen.findByRole("alertdialog")
    fireEvent.click(within(confirm).getByRole("button", { name: "rollbackConfirm" }))
    await waitFor(() => expect(api.rollbackPromotion).toHaveBeenCalledWith("p1"))
    await waitFor(() => expect(screen.getAllByText("statusRolledBack").length).toBeGreaterThan(0))
  })

  it("says why a promotion cannot be rolled back, without the action", async () => {
    const dialog = await openDeployed({ ...deployed, target_previous: "none" })
    expect(within(dialog).getByText("rollbackFirstDeployment")).toBeTruthy()
    expect(within(dialog).queryByRole("button", { name: /rollback/ })).toBeNull()
  })

  it("lists rolled back promotions in the status filter", async () => {
    vi.mocked(api.listEnvironments).mockResolvedValue([])
    vi.mocked(api.listPromotions).mockResolvedValue([{ ...deployed, status: "rolled_back" }])
    render(<PromotionsPage />)
    expect(await screen.findByText("statusRolledBack")).toBeTruthy()
  })
})
