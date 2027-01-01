// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import PlanApplicationsPage from "@/app/(dashboard)/apps/page"
import { api } from "@/lib/api-client"
import { usePlansStore } from "@/stores/plans-store"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"
import type { PlanApplication } from "@/types/plans"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return {
    ...actual,
    api: { listPlanApplications: vi.fn(), createPlanApplication: vi.fn(), archivePlanApplication: vi.fn() },
  }
})
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string, values?: Record<string, unknown>) =>
    values ? `${key} ${JSON.stringify(values)}` : key,
}))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const app = (over: Partial<PlanApplication> = {}): PlanApplication => ({
  id: "app1", slug: "shop", name: "Shop", description: "Web shop", status: "active", owner_id: "u1", version: 4, ...over,
})

beforeEach(() => usePlansStore.getState().reset())
afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

const click = async (el: HTMLElement) => {
  await act(async () => { fireEvent.click(el) })
}

describe("console: applications of the plans model", () => {
  it("lists the applications", async () => {
    vi.mocked(api.listPlanApplications).mockResolvedValue([app(), app({ id: "app2", slug: "old", name: "Old", status: "archived" })])
    render(<PlanApplicationsPage />)
    expect(await screen.findByText("Shop")).toBeTruthy()
    const old = screen.getByText("Old").closest("tr") as HTMLElement
    expect(within(old).queryByRole("button", { name: "archive" })).toBeNull()
  })

  it("creates an application", async () => {
    vi.mocked(api.listPlanApplications).mockResolvedValue([])
    vi.mocked(api.createPlanApplication).mockResolvedValue(app({ id: "app3", slug: "mobile", name: "Mobile" }))
    render(<PlanApplicationsPage />)
    await click(await screen.findByRole("button", { name: "new" }))
    const dialog = await screen.findByRole("dialog")
    await act(async () => {
      fireEvent.change(within(dialog).getByLabelText("slug"), { target: { value: "mobile" } })
      fireEvent.change(within(dialog).getByLabelText("name"), { target: { value: "Mobile" } })
    })
    await click(within(dialog).getByRole("button", { name: "create" }))
    expect(api.createPlanApplication).toHaveBeenCalledWith({ slug: "mobile", name: "Mobile", description: "" })
    expect(await screen.findByText("Mobile")).toBeTruthy()
  })

  it("archives an application with its version", async () => {
    vi.mocked(api.listPlanApplications).mockResolvedValue([app()])
    vi.mocked(api.archivePlanApplication).mockResolvedValue(app({ status: "archived", version: 5 }))
    render(<PlanApplicationsPage />)
    const row = (await screen.findByText("Shop")).closest("tr") as HTMLElement
    await click(within(row).getByRole("button", { name: "archive" }))
    const confirm = await screen.findByRole("alertdialog")
    await click(within(confirm).getByRole("button", { name: "archiveConfirm" }))
    expect(api.archivePlanApplication).toHaveBeenCalledWith("app1", 4)
  })

  it("has every text in both languages", () => {
    for (const messages of [en, ptBR]) {
      const ns = (messages as Record<string, unknown>).planApplications as Record<string, string>
      for (const key of ["title", "new", "slug", "name", "create", "archive", "archiveConfirm"]) {
        expect(typeof ns?.[key], key).toBe("string")
      }
    }
  })
})

it("review d7c1aae: keeps a newly created application when the initial list arrives late", async () => {
  const slow = Promise.withResolvers<PlanApplication[]>()
  vi.mocked(api.listPlanApplications).mockReturnValueOnce(slow.promise)
  vi.mocked(api.createPlanApplication).mockResolvedValueOnce(app({ id: "app3", slug: "mobile", name: "Mobile" }))
  render(<PlanApplicationsPage />)
  await click(await screen.findByRole("button", { name: "new" }))
  const dialog = await screen.findByRole("dialog")
  await act(async () => {
    fireEvent.change(within(dialog).getByLabelText("slug"), { target: { value: "mobile" } })
    fireEvent.change(within(dialog).getByLabelText("name"), { target: { value: "Mobile" } })
  })
  await click(within(dialog).getByRole("button", { name: "create" }))
  expect(await screen.findByText("Mobile")).toBeTruthy()
  await act(async () => { slow.resolve([app()]) })
  expect(usePlansStore.getState().applications.map(a => a.id).sort()).toEqual(["app1", "app3"])
})

it("review d7c1aae: clears the displayed applications on a new session in another tab", async () => {
  vi.mocked(api.listPlanApplications).mockResolvedValueOnce([app()]).mockResolvedValue([])
  render(<PlanApplicationsPage />)
  expect(await screen.findByText("Web shop")).toBeTruthy()
  await act(async () => {
    window.dispatchEvent(new StorageEvent("storage", { key: "session_id", oldValue: "A", newValue: "B" }))
  })
  expect(screen.queryByText("Web shop")).toBeNull()
})

describe("review 8f61bfe: application dialogs across sessions", () => {
  it("drops an archive confirmation when another session takes over", async () => {
    vi.mocked(api.listPlanApplications).mockResolvedValueOnce([app()]).mockResolvedValue([])
    render(<PlanApplicationsPage />)
    const row = (await screen.findByText("Shop")).closest("tr") as HTMLElement
    await click(within(row).getByRole("button", { name: "archive" }))
    expect((await screen.findByRole("alertdialog")).textContent).toContain("Shop")
    await act(async () => {
      window.dispatchEvent(new StorageEvent("storage", { key: "session_id", oldValue: "A", newValue: "B" }))
    })
    expect(usePlansStore.getState().applications).toEqual([])
    expect(screen.queryByRole("alertdialog")?.textContent ?? "").not.toContain("Shop")
  })

  it("forgets the open application draft on sign-out in another tab", async () => {
    vi.mocked(api.listPlanApplications).mockResolvedValue([])
    render(<PlanApplicationsPage />)
    await click(await screen.findByRole("button", { name: "new" }))
    const dialog = await screen.findByRole("dialog")
    await act(async () => {
      fireEvent.change(within(dialog).getByLabelText("name"), { target: { value: "First draft" } })
    })
    expect(screen.getByDisplayValue("First draft")).toBeTruthy()
    await act(async () => {
      window.dispatchEvent(new StorageEvent("storage", { key: "access_token", oldValue: "A", newValue: null }))
    })
    expect(screen.queryByDisplayValue("First draft")).toBeNull()
  })
})

it("says the session ended on a sign-out elsewhere, and reads nothing until a new one", async () => {
  vi.mocked(api.listPlanApplications).mockResolvedValue([app()])
  render(<PlanApplicationsPage />)
  expect(await screen.findByText("Shop")).toBeTruthy()
  const reads = vi.mocked(api.listPlanApplications).mock.calls.length
  await act(async () => {
    window.dispatchEvent(new StorageEvent("storage", { key: "access_token", oldValue: "A", newValue: null }))
  })
  expect(screen.queryByText("Shop")).toBeNull()
  expect(screen.getByText("sessionEnded")).toBeTruthy()
  expect(vi.mocked(api.listPlanApplications).mock.calls.length).toBe(reads)
})
