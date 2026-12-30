// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, render, screen } from "./intl"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import ApiCatalogPage from "@/app/(public)/apis/page"
import { portalApi, type PortalApiSummary } from "@/lib/api-client"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return { ...actual, portalApi: { getCategories: vi.fn(), listAPIs: vi.fn() } }
})

const api: PortalApiSummary = {
  id: "a1",
  name: "Orders",
  description: "",
  version: "1.0",
  lifecycle_status: "active",
  categories: [],
  has_openapi_spec: true,
  plan_count: 1,
  created_at: "2026-12-29T10:00:00Z",
}

beforeEach(() => {
  vi.useFakeTimers()
  vi.mocked(portalApi.getCategories).mockResolvedValue({ categories: [] })
})
afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.clearAllMocks()
})

async function open(locale: "en" | "pt-BR" = "en") {
  render(<ApiCatalogPage />, { locale })
  // The catalog waits for the search box to settle before it loads.
  await act(async () => {
    await vi.advanceTimersByTimeAsync(300)
  })
}

describe("API catalog", () => {
  it("counts the APIs and their plans in the portal's language", async () => {
    vi.mocked(portalApi.listAPIs).mockResolvedValue({ apis: [api, { ...api, id: "a2", name: "Billing", plan_count: 2 }], total: 2 })
    await open("pt-BR")
    expect(screen.getByText("2 APIs disponíveis")).toBeTruthy()
    expect(screen.getByText("1 plano")).toBeTruthy()
    expect(screen.getByText("2 planos")).toBeTruthy()
    expect(screen.getAllByText("Ativa")).toHaveLength(2)
  })

  it("says one API in the singular", async () => {
    vi.mocked(portalApi.listAPIs).mockResolvedValue({ apis: [api], total: 1 })
    await open()
    expect(screen.getByText("1 API available")).toBeTruthy()
    expect(screen.getByText("1 plan")).toBeTruthy()
  })

  it("distinguishes a load failure from an empty catalog", async () => {
    vi.mocked(portalApi.listAPIs).mockRejectedValue(new Error("offline"))
    await open()
    expect(screen.getByRole("alert").textContent).toMatch(/could not be loaded/)
    expect(screen.queryByText("No APIs found")).toBeNull()
  })
})
