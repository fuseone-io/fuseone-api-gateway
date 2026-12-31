// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen, waitFor, within } from "./intl"
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest"
import { toast } from "sonner"
import KeysPage from "@/app/(dashboard)/keys/page"
import { ApiError, portalApi, type PortalSubscription } from "@/lib/api-client"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return { ...actual, portalApi: { listMySubscriptions: vi.fn(), issueKey: vi.fn() } }
})
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const writeText = vi.fn().mockResolvedValue(undefined)
beforeEach(() => {
  Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true })
})
afterEach(() => {
  cleanup()
  vi.clearAllMocks()
})

const base: PortalSubscription = {
  id: "s1",
  consumer_username: "dev-s1",
  api_definition_id: "a1",
  plan_id: "gold",
  origin: "portal",
  status: "active",
  api_name: "Orders",
  plan_name: "gold",
  has_key: false,
  requested_at: "2026-12-29T10:00:00Z",
  created_at: "2026-12-29T10:00:00Z",
  updated_at: "2026-12-29T10:00:00Z",
}

function show(subs: PortalSubscription[]) {
  vi.mocked(portalApi.listMySubscriptions).mockResolvedValue({ subscriptions: subs })
  render(<KeysPage />)
}

function card(name: string) {
  return screen.getByText(name).closest("[data-subscription]") as HTMLElement
}

async function generate() {
  const button = await screen.findByRole("button", { name: "Generate key" })
  await act(async () => { fireEvent.click(button) })
  const dialog = screen.queryByRole("dialog")
  const confirm = dialog && within(dialog).queryByRole("button", { name: "Generate key" })
  if (confirm) await act(async () => { fireEvent.click(confirm) })
}

describe("API keys page", () => {
  it("speaks Portuguese when the portal is in Portuguese", async () => {
    vi.mocked(portalApi.listMySubscriptions).mockResolvedValue({
      subscriptions: [base, { ...base, id: "s2", api_name: "Invoices", status: "pending" }],
    })
    render(<KeysPage />, { locale: "pt-BR" })
    expect(await screen.findByRole("heading", { name: "Chaves de API" })).toBeTruthy()
    expect(within(card("Invoices")).getByText("Pendente")).toBeTruthy()
    expect(within(card("Invoices")).getByText(/aguarda aprovação/)).toBeTruthy()
    vi.mocked(portalApi.issueKey).mockResolvedValue({ key: "test", issued_at: base.created_at, pending_environments: 1 })
    fireEvent.click(within(card("Orders")).getByRole("button", { name: "Gerar chave" }))
    const confirm = await screen.findByRole("dialog")
    expect(within(confirm).getByText(/substitui qualquer chave/)).toBeTruthy()
    await act(async () => { fireEvent.click(within(confirm).getByRole("button", { name: "Gerar chave" })) })
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByText("Sua chave para Orders")).toBeTruthy()
    expect(within(dialog).getByText(/em 1 ambiente\./)).toBeTruthy()
    expect(within(dialog).getByRole("button", { name: "Já guardei a chave" })).toBeTruthy()
  })

  it("dates a key in the portal's language", async () => {
    show([{ ...base, has_key: true, key_issued_at: "2026-12-29T12:00:00Z" }])
    expect(await screen.findByText(/^Key generated on Dec 29, 2026/)).toBeTruthy()
  })

  it("asks before generating because another tab could have issued a key already", async () => {
    show([base])
    vi.mocked(portalApi.issueKey).mockResolvedValue({ key: "test", issued_at: base.created_at, pending_environments: 0 })
    fireEvent.click(await screen.findByRole("button", { name: "Generate key" }))
    const dialog = await screen.findByRole("dialog")
    expect(portalApi.issueKey).not.toHaveBeenCalled()
    expect(within(dialog).getByText(/replaces any existing key/i)).toBeTruthy()
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }))
    expect(portalApi.issueKey).not.toHaveBeenCalled()
  })

  it("allows only one issue at a time so another response cannot replace a one-time key", async () => {
    show([base, { ...base, id: "s2", api_name: "Invoices", has_key: true }])
    let finish!: () => void
    vi.mocked(portalApi.issueKey).mockReturnValueOnce(new Promise((resolve) => {
      finish = () => resolve({ key: "test", issued_at: base.created_at, pending_environments: 0 })
    }))
    await generate()
    const rotate = within(card("Invoices")).getByRole("button", { name: "Rotate key" })
    expect(rotate).toBeDisabled()
    await act(async () => finish())
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByDisplayValue("test")).toBeTruthy()
    fireEvent.click(within(dialog).getByRole("button", { name: "I have stored the key" }))
    await waitFor(() => expect(rotate).toBeEnabled())
  })

  it("issues the first key of an active subscription and shows it once", async () => {
    show([base])
    vi.mocked(portalApi.issueKey).mockResolvedValue({
      key: "fo_secret-key",
      issued_at: "2026-12-29T12:00:00Z",
      pending_environments: 0,
    })
    await generate()
    await waitFor(() => expect(portalApi.issueKey).toHaveBeenCalledWith("s1"))
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByDisplayValue("fo_secret-key")).toBeTruthy()
    expect(within(dialog).getByText(/will not be shown again/)).toBeTruthy()

    fireEvent.click(within(dialog).getByRole("button", { name: "Copy key" }))
    await waitFor(() => expect(writeText).toHaveBeenCalledWith("fo_secret-key"))

    fireEvent.click(within(dialog).getByRole("button", { name: "I have stored the key" }))
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull())
    // the key is gone from the page once the dialog is closed
    expect(screen.queryByDisplayValue("fo_secret-key")).toBeNull()
    expect(document.body.textContent).not.toContain("fo_secret-key")
    expect(within(card("Orders")).getByRole("button", { name: "Rotate key" })).toBeTruthy()
  })

  it("asks before rotating, since the current key stops working", async () => {
    show([{ ...base, has_key: true, key_issued_at: "2026-12-28T09:00:00Z" }])
    vi.mocked(portalApi.issueKey).mockResolvedValue({
      key: "fo_new",
      issued_at: "2026-12-29T12:00:00Z",
      pending_environments: 0,
    })
    fireEvent.click(await screen.findByRole("button", { name: "Rotate key" }))
    const confirm = await screen.findByRole("dialog")
    expect(within(confirm).getByText(/current key stops working/)).toBeTruthy()
    expect(within(confirm).queryByText(/right away/)).toBeNull()
    expect(portalApi.issueKey).not.toHaveBeenCalled()
    fireEvent.click(within(confirm).getByRole("button", { name: "Rotate key" }))
    await waitFor(() => expect(portalApi.issueKey).toHaveBeenCalledWith("s1"))
    expect(await screen.findByDisplayValue("fo_new")).toBeTruthy()
  })

  it("says when the key is still being set up in some environments", async () => {
    show([base])
    vi.mocked(portalApi.issueKey).mockResolvedValue({
      key: "fo_k",
      issued_at: "2026-12-29T12:00:00Z",
      pending_environments: 2,
    })
    await generate()
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByText(/2 environments/)).toBeTruthy()
  })

  it("says when the gateway has not confirmed the key, apart from where it is still being set up", async () => {
    show([base])
    vi.mocked(portalApi.issueKey).mockResolvedValue({
      key: "fo_k",
      issued_at: "2026-12-29T12:00:00Z",
      pending_environments: 1,
      unconfirmed_environments: 2,
    })
    await generate()
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByText(/still being set up in 1 environment\./)).toBeTruthy()
    const unconfirmed = within(dialog).getByText(/has not yet confirmed .* in 2 environments\./)
    expect(unconfirmed.textContent).not.toMatch(/refus|reject|invalid/i)
    expect(within(dialog).getByDisplayValue("fo_k")).toBeTruthy()
  })

  it("names one unconfirmed environment in the singular", async () => {
    show([base])
    vi.mocked(portalApi.issueKey).mockResolvedValue({
      key: "fo_k",
      issued_at: "2026-12-29T12:00:00Z",
      pending_environments: 0,
      unconfirmed_environments: 1,
    })
    await generate()
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByText(/has not yet confirmed .* in 1 environment\./)).toBeTruthy()
    expect(within(dialog).queryByText(/still being set up/)).toBeNull()
  })

  it("shows no confirmation warning when an earlier backend leaves the count out", async () => {
    show([base])
    vi.mocked(portalApi.issueKey).mockResolvedValue({
      key: "fo_k",
      issued_at: "2026-12-29T12:00:00Z",
      pending_environments: 0,
    })
    await generate()
    const dialog = await screen.findByRole("dialog")
    expect(within(dialog).getByDisplayValue("fo_k")).toBeTruthy()
    expect(within(dialog).queryByText(/has not yet confirmed/)).toBeNull()
  })

  for (const [count, text] of [[1, /ainda não confirmou .* em 1 ambiente\./], [3, /ainda não confirmou .* em 3 ambientes\./]] as const) {
    it(`says in Portuguese that ${count} environment(s) did not confirm the key`, async () => {
      vi.mocked(portalApi.listMySubscriptions).mockResolvedValue({ subscriptions: [base] })
      render(<KeysPage />, { locale: "pt-BR" })
      vi.mocked(portalApi.issueKey).mockResolvedValue({
        key: "fo_k",
        issued_at: "2026-12-29T12:00:00Z",
        pending_environments: 0,
        unconfirmed_environments: count,
      })
      fireEvent.click(await screen.findByRole("button", { name: "Gerar chave" }))
      const confirm = await screen.findByRole("dialog")
      await act(async () => { fireEvent.click(within(confirm).getByRole("button", { name: "Gerar chave" })) })
      const dialog = await screen.findByRole("dialog")
      const unconfirmed = within(dialog).getByText(text)
      expect(unconfirmed.textContent).not.toMatch(/recus|rejeit|inválid/i)
    })
  }

  it("issues keys for active subscriptions only", async () => {
    show([
      { ...base, id: "p", api_name: "Pending API", status: "pending" },
      { ...base, id: "s", api_name: "Suspended API", status: "suspended", has_key: true },
      { ...base, id: "r", api_name: "Revoked API", status: "revoked" },
    ])
    expect(await screen.findByText("Pending API")).toBeTruthy()
    expect(within(card("Pending API")).queryByRole("button")).toBeNull()
    expect(within(card("Pending API")).getByText(/awaiting approval/)).toBeTruthy()
    expect(within(card("Suspended API")).queryByRole("button")).toBeNull()
    expect(within(card("Suspended API")).getByText(/does not work until it is reactivated/)).toBeTruthy()
    expect(screen.queryByText("Revoked API")).toBeNull()
  })

  it("shows why a key could not be issued", async () => {
    show([base])
    vi.mocked(portalApi.issueKey).mockRejectedValue(
      new ApiError(409, "Conflict", { error: { message: "the subscription is not active" } }),
    )
    await generate()
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("the subscription is not active"))
    expect(screen.queryByRole("dialog")).toBeNull()
  })

  it("says when the account's role may not generate keys", async () => {
    show([base])
    vi.mocked(portalApi.issueKey).mockRejectedValue(
      new ApiError(403, "Forbidden", { error: { code: "FORBIDDEN", message: "Insufficient permissions" } }),
    )
    await generate()
    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith("Your account cannot generate API keys. Ask an administrator for access."),
    )
    expect(screen.queryByRole("dialog")).toBeNull()
  })

  it("invites to subscribe when there is nothing to show", async () => {
    show([{ ...base, status: "revoked" }])
    expect(await screen.findByText("No subscriptions yet")).toBeTruthy()
    expect(screen.getByRole("link", { name: "Browse APIs" }).getAttribute("href")).toBe("/apis")
  })
})
