// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, render, screen, waitFor, within } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"
import ApplicationsPage from "@/app/(dashboard)/applications/page"
import ApplicationDetailPage from "@/app/(dashboard)/applications/[id]/page"
import { api } from "@/lib/api-client"

vi.mock("@/lib/api-client", () => ({
  api: { listResource: vi.fn(), getResource: vi.fn(), listSubscriptions: vi.fn(), updateResource: vi.fn() },
}))
const params = { id: "dev-s2" }
vi.mock("next/navigation", () => ({
  useParams: () => params,
  useRouter: () => ({ push: vi.fn() }),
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

const portalConsumer = {
  username: "dev-s2",
  desc: "orders - ana",
  group_id: "gold",
  labels: { _fuseone_service: "svc-1", _fuseone_subscription: "s2" },
  plugins: { "key-auth": { key: "fo_x" } },
}
const consoleConsumer = { username: "ops", desc: "operations", plugins: { "key-auth": { key: "k" } } }
const groups = { total: 1, list: [{ key: "g", value: { id: "gold", desc: "Gold plan" } }] }

function list(values: object[]) {
  return { total: values.length, list: values.map((value, i) => ({ key: String(i), value })) }
}

describe("applications list", () => {
  it("lets the console change its applications, and only view the developer portal's", async () => {
    vi.mocked(api.listResource).mockImplementation(async (resource: string) =>
      (resource === "consumer-groups" ? groups : list([consoleConsumer, portalConsumer])) as never,
    )
    render(<ApplicationsPage />)
    const portal = (await screen.findByText("dev-s2")).closest("tr")!
    const ops = screen.getByText("ops").closest("tr")!
    expect(within(portal).getByText("fromPortal")).toBeTruthy()
    expect(within(portal).getByRole("link", { name: /view/ }).getAttribute("href")).toBe("/applications/dev-s2")
    expect(within(portal).queryByRole("button")).toBeNull()
    expect(within(ops).queryByText("fromPortal")).toBeNull()
    expect(within(ops).getByRole("button")).toBeTruthy()
  })
})

describe("application detail", () => {
  function open(consumer: object, subs: object[] = []) {
    params.id = (consumer as { username: string }).username
    vi.mocked(api.getResource).mockResolvedValue(consumer as never)
    vi.mocked(api.listResource).mockResolvedValue(groups as never)
    vi.mocked(api.listSubscriptions).mockResolvedValue(subs as never)
    render(<ApplicationDetailPage />)
  }

  it("shows a developer portal application without letting it be changed", async () => {
    open(portalConsumer, [
      { id: "s2", consumer_username: "dev-s2", api_definition_id: "a1", plan_id: "gold", origin: "portal", status: "active", requested_at: "2026-12-29T10:00:00Z" },
    ])
    expect(await screen.findByText("portalManaged")).toBeTruthy()
    expect(screen.getByRole("link", { name: /portalManagedLink/ }).getAttribute("href")).toBe("/apis/a1/subscriptions")
    expect(screen.queryByRole("button", { name: /save/ })).toBeNull()
    expect(screen.queryByRole("button", { name: /subscriptions.subscribe/ })).toBeNull()
    // the fields sit in a disabled fieldset
    expect(screen.getByDisplayValue("orders - ana")).toBeDisabled()
    await waitFor(() => expect(screen.getAllByText("Gold plan").length).toBeGreaterThan(0))
  })

  it("keeps the console's applications editable", async () => {
    open(consoleConsumer)
    expect(await screen.findByRole("button", { name: /save/ })).toBeTruthy()
    expect(screen.queryByText("portalManaged")).toBeNull()
    expect(screen.getByDisplayValue("operations")).not.toBeDisabled()
  })
})
