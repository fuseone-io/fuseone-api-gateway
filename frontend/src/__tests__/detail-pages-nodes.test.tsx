// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// The Admin API answers a single resource as a node, { key, value }, as
// listResource does. The detail pages edit the value: they must show what
// the resource holds, and saving must keep it, not replace it with empty fields.
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react"
import type { ReactElement } from "react"
import { afterEach, describe, expect, it, vi } from "vitest"
import PlanDetailPage from "@/app/(dashboard)/plans/[id]/page"
import GlobalRuleDetailPage from "@/app/(dashboard)/global-rules/[id]/page"
import PluginConfigDetailPage from "@/app/(dashboard)/plugin-configs/[id]/page"
import SSLDetailPage from "@/app/(dashboard)/ssl/[id]/page"
import StreamRouteDetailPage from "@/app/(dashboard)/stream-routes/[id]/page"
import { api } from "@/lib/api-client"

vi.mock("@/lib/api-client", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/lib/api-client")>()
  return {
    ...actual,
    api: { getResource: vi.fn(), listResource: vi.fn(), updateResource: vi.fn() },
  }
})
const params = vi.hoisted(() => ({ id: "" }))
vi.mock("next/navigation", () => ({
  useParams: () => params,
  useRouter: () => ({ push: vi.fn(), back: vi.fn() }),
}))
vi.mock("next-intl", () => ({
  useTranslations: () => (key: string) => key,
}))
const shown = vi.hoisted(() => ({ error: vi.fn() }))
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: shown.error } }))
vi.mock("@/components/stream-port-warning", () => ({ StreamPortWarning: () => null }))

afterEach(() => {
  cleanup()
  vi.resetAllMocks()
})

const limits = {
  "limit-count": { count: 1000, time_window: 86400, key_type: "var", key: "consumer_name", policy: "local" },
  "response-rewrite": { headers: { set: { "X-Plano": "gratuito" } } },
}

async function open(page: ReactElement, kind: string, id: string, value: object | undefined) {
  params.id = id
  vi.mocked(api.getResource).mockResolvedValue({ key: `/apisix/${kind}/${id}`, value } as never)
  vi.mocked(api.listResource).mockResolvedValue({ list: [], total: 0 } as never)
  vi.mocked(api.updateResource).mockResolvedValue({} as never)
  render(page)
  await waitFor(() => expect(api.getResource).toHaveBeenCalledWith(kind, id))
}

async function save(name: string) {
  await act(async () => { fireEvent.click(await screen.findByRole("button", { name })) })
  await waitFor(() => expect(api.updateResource).toHaveBeenCalledTimes(1))
  return vi.mocked(api.updateResource).mock.calls[0]
}

describe("console detail pages read the resource out of its node", () => {
  it("plan: shows its description and policies, and saving keeps them", async () => {
    await open(<PlanDetailPage />, "consumer-groups", "gratuito",
      { id: "gratuito", desc: "Para experimentar", plugins: limits })
    expect(await screen.findByDisplayValue("Para experimentar")).toBeTruthy()
    expect(screen.queryByText("noPolicies")).toBeNull()
    const [kind, id, body] = await save("save")
    expect([kind, id]).toEqual(["consumer-groups", "gratuito"])
    expect(body).toEqual({ desc: "Para experimentar", plugins: limits })
  })

  it("global policy: shows its plugins, and saving keeps them", async () => {
    await open(<GlobalRuleDetailPage />, "global-rules", "edge", { id: "edge", plugins: limits })
    await screen.findByRole("button", { name: "save" })
    expect(screen.queryByText("notFound")).toBeNull()
    const [kind, id, body] = await save("save")
    expect([kind, id]).toEqual(["global-rules", "edge"])
    expect(body).toEqual({ plugins: limits })
  })

  it("plugin template: shows its name and plugins, and saving keeps them", async () => {
    await open(<PluginConfigDetailPage />, "plugin-configs", "tpl-1",
      { id: "tpl-1", desc: "Limites padrão", plugins: limits, labels: { team: "edge" } })
    expect(await screen.findByDisplayValue("Limites padrão")).toBeTruthy()
    const [kind, id, body] = await save("saveTemplate")
    expect([kind, id]).toEqual(["plugin-configs", "tpl-1"])
    expect(body).toEqual({ desc: "Limites padrão", plugins: limits, labels: { team: "edge" } })
  })

  it("certificate: shows its certificate and SNIs, and saving keeps them", async () => {
    const cert = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----"
    await open(<SSLDetailPage />, "ssls", "c1", { id: "c1", type: "server", cert, snis: ["api.example.com"], status: 1 })
    expect(await screen.findByText("api.example.com")).toBeTruthy()
    expect(screen.getByDisplayValue(/BEGIN CERTIFICATE/)).toBeTruthy()
    // the private key is never read back: an edit sends it again
    fireEvent.change(screen.getByPlaceholderText(/BEGIN RSA PRIVATE KEY/), { target: { value: "-----BEGIN PRIVATE KEY-----" } })
    const [kind, id, body] = await save("save")
    expect([kind, id]).toEqual(["ssls", "c1"])
    expect(body).toMatchObject({ cert, snis: ["api.example.com"], type: "server" })
  })

  it("stream route: shows its name and addresses, and saving keeps them", async () => {
    await open(<StreamRouteDetailPage />, "stream-routes", "s1", {
      id: "s1", name: "redis", desc: "cache", server_port: 9100,
      upstream: { type: "roundrobin", nodes: { "10.0.0.5:6379": 1 } },
    })
    expect(await screen.findByDisplayValue("redis")).toBeTruthy()
    const [kind, id, body] = await save("save")
    expect([kind, id]).toEqual(["stream-routes", "s1"])
    expect(body).toMatchObject({ name: "redis", desc: "cache", server_port: 9100 })
  })

  it("a node without a value is not found, and nothing can be saved over it", async () => {
    await open(<PlanDetailPage />, "consumer-groups", "ghost", undefined)
    expect(await screen.findByText("notFound")).toBeTruthy()
    expect(screen.queryByRole("button", { name: "save" })).toBeNull()
    expect(api.updateResource).not.toHaveBeenCalled()
    expect(shown.error).toHaveBeenCalled()
  })
})
