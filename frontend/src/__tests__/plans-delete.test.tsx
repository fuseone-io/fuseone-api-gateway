// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { toast } from "sonner"
import PlansPage from "@/app/(dashboard)/plans/page"
import { api, ApiError } from "@/lib/api-client"
import { EnvironmentChangedError } from "@/lib/active-environment"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return { ...actual, api: { listResource: vi.fn(), deleteResource: vi.fn() } }
})
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string, values?: Record<string, unknown>) =>
    values && "count" in values ? `${key}:${values.count}` : key,
}))
const shown = vi.hoisted(() => ({ error: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: shown.error } }))

const node = (value: object) => ({ key: "", value })

beforeEach(() => {
  vi.mocked(api.listResource).mockImplementation(async (kind: string) =>
    kind === "consumer-groups"
      ? ({ list: [node({ id: "gold", plugins: {} }), node({ id: "free", plugins: {} })], total: 2 } as never)
      : ({ list: [node({ username: "ana", group_id: "gold" }), node({ username: "rui", group_id: "gold" })], total: 2 } as never),
  )
})

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

async function askToDelete(plan: string) {
  render(<PlansPage />)
  const row = (await screen.findByText(plan)).closest("tr") as HTMLElement
  const menu = within(row).getAllByRole("button").at(-1) as HTMLElement
  await act(async () => {
    fireEvent.pointerDown(menu, { button: 0, ctrlKey: false, pointerType: "mouse" })
  })
  await act(async () => { fireEvent.click(await screen.findByRole("menuitem", { name: /delete/ })) })
  return screen.findByRole("alertdialog")
}

describe("console: deleting a plan", () => {
  it("tells a plan with members cannot be deleted, and does not try", async () => {
    const dialog = await askToDelete("gold")
    expect(within(dialog).getByText("deleteDialog.hasMembers:2")).toBeTruthy()
    const confirm = within(dialog).getByRole("button", { name: "delete" })
    expect(confirm.hasAttribute("disabled")).toBe(true)
    fireEvent.click(confirm)
    expect(api.deleteResource).not.toHaveBeenCalled()
  })

  it("deletes a plan without members", async () => {
    vi.mocked(api.deleteResource).mockResolvedValue(undefined as never)
    const dialog = await askToDelete("free")
    expect(within(dialog).queryByText(/deleteDialog.hasMembers/)).toBeNull()
    await act(async () => { fireEvent.click(within(dialog).getByRole("button", { name: "delete" })) })
    await waitFor(() => expect(api.deleteResource).toHaveBeenCalledWith("consumer-groups", "free"))
    expect(toast.success).toHaveBeenCalledWith("toasts.deleted")
  })

  it.each([
    ["a server failure", new ApiError("Failed", 500, "INTERNAL"), "toasts.failedDelete"],
    ["a network failure", new TypeError("Failed to fetch"), "toasts.failedDelete"],
    ["a refusal", new ApiError("can not delete this consumer_group", 400), "can not delete this consumer_group"],
  ])("tells %s", async (_, failure, message) => {
    vi.mocked(api.deleteResource).mockRejectedValue(failure)
    const dialog = await askToDelete("free")
    await act(async () => { fireEvent.click(within(dialog).getByRole("button", { name: "delete" })) })
    await waitFor(() => expect(shown.error).toHaveBeenCalledWith(message))
  })

  it("stays quiet when the tab changed environment", async () => {
    vi.mocked(api.deleteResource).mockRejectedValue(new EnvironmentChangedError())
    const dialog = await askToDelete("free")
    await act(async () => { fireEvent.click(within(dialog).getByRole("button", { name: "delete" })) })
    await waitFor(() => expect(api.deleteResource).toHaveBeenCalled())
    expect(shown.error).not.toHaveBeenCalled()
  })
})

it("counts actual members even when the plan ID is a built-in property name", async () => {
  vi.mocked(api.listResource).mockImplementation(async (kind: string) =>
    kind === "consumer-groups"
      ? ({ list: [node({ id: "constructor" })], total: 1 } as never)
      : ({ list: [node({ username: "ana", group_id: "constructor" })], total: 1 } as never),
  )
  const dialog = await askToDelete("constructor")
  expect(within(dialog).getByRole("button", { name: "delete" })).toBeDisabled()
  expect(within(dialog).getByText("deleteDialog.hasMembers:1")).toBeTruthy()
})
