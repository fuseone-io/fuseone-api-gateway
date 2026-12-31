// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { cleanup, render, screen, within } from "@testing-library/react"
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
  id: "a1", user_id: "u1", user_name: "ana", action: "update", resource_type: "routes", resource_id: "r1",
  details: "", ip_address: "198.51.100.7", user_agent: "", status: "success", actor_kind: "person",
  created_at: "2026-12-31T12:00:00Z", ...over,
})

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

describe("audit log and service accounts", () => {
  it("tells a service account's action from a person's", async () => {
    vi.mocked(api.listAuditLogs).mockResolvedValue({
      data: [
        log({ id: "a1", user_name: "terrakube", actor_kind: "service", api_token_id: "t1", api_token_name: "ci" }),
        log({ id: "a2", user_name: "ana", action: "suspend", resource_type: "service_account" }),
      ],
      meta: { total: 2, page: 1, page_size: 50 },
    })
    render(<AuditPage />)
    const row = (await screen.findByText("terrakube")).closest("tr") as HTMLElement
    expect(within(row).getByText("serviceAccountActor")).toBeInTheDocument()
    expect(within(row).getByText("ci")).toBeInTheDocument()
    const person = screen.getByText("ana").closest("tr") as HTMLElement
    expect(within(person).queryByText("serviceAccountActor")).toBeNull()
  })

  it("filters service accounts and their transitions", () => {
    expect(AUDIT_ACTION_OPTIONS.map((o) => o.value)).toEqual(expect.arrayContaining(["suspend", "reactivate", "retire"]))
    expect(AUDIT_RESOURCE_OPTIONS.map((o) => o.value)).toContain("service_account")
    const audit = (m: unknown) => (m as { audit: Record<string, string> }).audit
    for (const messages of [en, ptBR]) {
      for (const o of [...AUDIT_ACTION_OPTIONS, ...AUDIT_RESOURCE_OPTIONS]) expect(audit(messages)[o.labelKey]).toBeTruthy()
      expect(audit(messages).serviceAccountActor).toBeTruthy()
    }
  })
})
