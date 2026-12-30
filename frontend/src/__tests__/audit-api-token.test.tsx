// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, render, screen } from "@testing-library/react"
import { afterEach, describe, expect, it, vi } from "vitest"
import AuditPage from "@/app/(dashboard)/audit/page"
import { api } from "@/lib/api-client"
import { AUDIT_ACTION_OPTIONS, AUDIT_RESOURCE_OPTIONS } from "@/lib/audit"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"
import type { AuditLog } from "@/types/auth"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return { ...actual, api: { listAuditLogs: vi.fn() } }
})
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string, values?: Record<string, unknown>) =>
    values ? `${key} ${JSON.stringify(values)}` : key,
}))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }))

const log = (over: Partial<AuditLog>): AuditLog => ({
  id: "a1",
  user_id: "u1",
  user_name: "ana",
  action: "update",
  resource_type: "route",
  resource_id: "r1",
  details: "",
  ip_address: "198.51.100.7",
  user_agent: "",
  status: "success",
  created_at: "2026-12-30T12:00:00Z",
  ...over,
})

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

describe("audit log", () => {
  it("names the API token an action was taken with", async () => {
    vi.mocked(api.listAuditLogs).mockResolvedValue({
      data: [
        log({ id: "a1", api_token_id: "t1", api_token_name: "terraform" }),
        log({ id: "a2", user_name: "bob" }),
      ],
      meta: { total: 2, page: 1, page_size: 50 },
    })
    render(<AuditPage />)
    const badge = await screen.findByText("terraform")
    expect(badge.closest("[title]")).toHaveAttribute("title", expect.stringContaining("viaApiToken"))
    expect(screen.getByText("bob")).toBeInTheDocument()
    expect(screen.getAllByTitle(/viaApiToken/)).toHaveLength(1)
  })

  it("filters token issuance and revocation", () => {
    expect(AUDIT_ACTION_OPTIONS.map((o) => o.value)).toEqual(
      expect.arrayContaining(["all", "create", "update", "delete", "login", "logout", "revoke"]),
    )
    expect(AUDIT_RESOURCE_OPTIONS.map((o) => o.value)).toEqual(
      expect.arrayContaining(["all", "route", "user", "role", "api_token"]),
    )
    const audit = (m: unknown) => (m as { audit: Record<string, string> }).audit
    for (const messages of [en, ptBR]) {
      for (const o of [...AUDIT_ACTION_OPTIONS, ...AUDIT_RESOURCE_OPTIONS]) expect(audit(messages)[o.labelKey]).toBeTruthy()
      expect(audit(messages).viaApiToken).toBeTruthy()
    }
  })
})
