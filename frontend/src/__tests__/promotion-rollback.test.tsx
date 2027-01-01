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

describe("promotions page: a promotion that cannot run as the target is", () => {
  const refused: PromotionRequest = {
    ...deployed, id: "p2", status: "pending", deployed_at: undefined, target_previous: undefined,
    diff_summary: { target_absent: true, plans_refusal: "adhere_target", plans: {
      mode: { from: "none", to: "plans" }, revisions: [{ plan_id: "00000000-0000-4000-8000-000000000041", from: null, to: 1 }] } },
  }
  async function open(promo: PromotionRequest, status: string) {
    vi.mocked(api.listEnvironments).mockResolvedValue([])
    vi.mocked(api.listPromotions).mockResolvedValue([promo])
    render(<PromotionsPage />)
    fireEvent.click(await screen.findByText(status))
    return screen.getByRole("dialog")
  }

  it("shows the plans as a preview, says what to do first, and offers only the rejection", async () => {
    const dialog = await open(refused, "statusPending")
    expect(within(dialog).getByText("plansRefusal.adhere_target")).toBeTruthy()
    expect(within(dialog).getByText("preview")).toBeTruthy()
    expect(dialog.textContent).toContain("plans.modes.none")
    expect(within(dialog).queryByRole("button", { name: /^approve$/ })).toBeNull()
    expect(within(dialog).getByRole("button", { name: /reject/ })).toBeTruthy()
  })

  it("does not offer the deployment of an approved one", async () => {
    const dialog = await open({ ...refused, status: "approved" }, "statusApproved")
    expect(within(dialog).getByText("plansRefusal.adhere_target")).toBeTruthy()
    expect(within(dialog).queryByRole("button", { name: /deployToTarget/ })).toBeNull()
  })

  it("still offers the approval of one that can run", async () => {
    const dialog = await open({ ...refused, diff_summary: { ...refused.diff_summary, target_absent: false,
      plans_refusal: undefined } }, "statusPending")
    expect(within(dialog).queryByText(/plansRefusal/)).toBeNull()
    expect(within(dialog).getByRole("button", { name: /^approve$/ })).toBeTruthy()
  })

  it("has the texts in both languages", async () => {
    const en = (await import("@/i18n/messages/en.json")).default as Record<string, Record<string, unknown>>
    const ptBR = (await import("@/i18n/messages/pt-BR.json")).default as Record<string, Record<string, unknown>>
    for (const messages of [en, ptBR]) {
      const promotions = messages.promotions as Record<string, unknown>
      expect(typeof promotions.preview).toBe("string")
      for (const code of ["adhere_target", "legacy_target", "unrecorded"]) {
        expect(typeof (promotions.plansRefusal as Record<string, unknown>)[code], code).toBe("string")
      }
    }
  })
})

it("review 8f61bfe: recognizes a legacy target in a plans preview stored before plans_refusal existed", async () => {
  // d7c1aae wrote a legacy to plans mode change, but no refusal field.
  const prior: PromotionRequest = {
    ...deployed, id: "old", status: "pending", deployed_at: undefined, target_previous: undefined,
    diff_summary: { plans: {
      mode: { from: "legacy", to: "plans" }, revisions: [{ plan_id: "00000000-0000-4000-8000-000000000041", from: null, to: 1 }],
    } },
  }
  vi.mocked(api.listEnvironments).mockResolvedValue([])
  vi.mocked(api.listPromotions).mockResolvedValue([prior])
  render(<PromotionsPage />)
  fireEvent.click(await screen.findByText("statusPending"))
  const dialog = screen.getByRole("dialog")
  expect(dialog.textContent).toContain("plans.modes.legacy")
  expect.soft(within(dialog).queryByRole("button", { name: /^approve$/ })).toBeNull()
  expect.soft(dialog.textContent).toContain("plansRefusal.adhere_target")
})

it("review 8f61bfe: an already adhered target may have no current deployment", async () => {
  const known: PromotionRequest = {
    ...deployed, id: "adhered", status: "pending", deployed_at: undefined, target_previous: undefined,
    diff_summary: { target_absent: true, plans: {
      mode: { from: "none", to: "plans" }, revisions: [{ plan_id: "00000000-0000-4000-8000-000000000041", from: null, to: 1 }],
    } },
  }
  vi.mocked(api.listEnvironments).mockResolvedValue([])
  vi.mocked(api.listPromotions).mockResolvedValue([known])
  render(<PromotionsPage />)
  fireEvent.click(await screen.findByText("statusPending"))
  const dialog = screen.getByRole("dialog")
  expect(within(dialog).getByRole("button", { name: /^approve$/ })).toBeTruthy()
})

it("recognizes a promotion back to legacy stored before plans_refusal existed", async () => {
  const prior: PromotionRequest = {
    ...deployed, id: "old2", status: "pending", deployed_at: undefined, target_previous: undefined,
    diff_summary: { plans: { mode: { from: "plans", to: "legacy" }, revisions: [] } },
  }
  vi.mocked(api.listEnvironments).mockResolvedValue([])
  vi.mocked(api.listPromotions).mockResolvedValue([prior])
  render(<PromotionsPage />)
  fireEvent.click(await screen.findByText("statusPending"))
  const dialog = screen.getByRole("dialog")
  expect(dialog.textContent).toContain("plansRefusal.legacy_target")
  expect(within(dialog).queryByRole("button", { name: /^approve$/ })).toBeNull()
})
