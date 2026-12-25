// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, beforeEach, vi } from "vitest"
import {
  executionOrder,
  flowFromForm,
  formFromFlow,
  emptyFlowForm,
} from "@/lib/platform-flows"
import type { PlatformFlow } from "@/types/platform-flow"

vi.mock("@/lib/api-client", () => ({
  api: {
    listPlatformFlows: vi.fn(),
    savePlatformFlow: vi.fn(),
    createPlatformFlow: vi.fn(),
    deletePlatformFlow: vi.fn(),
  },
}))

import { api } from "@/lib/api-client"
import { usePlatformFlowStore } from "@/stores/platform-flow-store"

describe("executionOrder", () => {
  it("runs pre flows, then post flows, each by priority then id, without disabled ones", () => {
    const flows: PlatformFlow[] = [
      { id: "b", plugins: {} },
      { id: "late", stage: "post", priority: 9, plugins: {} },
      { id: "a", plugins: {} },
      { id: "first", priority: 10, plugins: {} },
      { id: "off", status: 0, priority: 99, plugins: {} },
    ]
    expect(executionOrder(flows).map((f) => f.id)).toEqual(["first", "a", "b", "late"])
  })
})

describe("flowFromForm", () => {
  it("builds a flow from the form fields", () => {
    const form = {
      ...emptyFlowForm(),
      id: "deny-internal",
      name: "Deny internal",
      stage: "post" as const,
      priority: "5",
      uris: "/internal/*\n/admin/*",
      hosts: "api.example.com",
      methods: ["GET", "POST"],
      vars: '[["arg_debug", "==", "1"]]',
      plugins: '{"ip-restriction": {"blacklist": ["10.0.0.0/8"]}}',
      enabled: false,
    }
    expect(flowFromForm(form)).toEqual({
      ok: true,
      flow: {
        id: "deny-internal",
        name: "Deny internal",
        stage: "post",
        priority: 5,
        status: 0,
        uris: ["/internal/*", "/admin/*"],
        hosts: ["api.example.com"],
        methods: ["GET", "POST"],
        vars: [["arg_debug", "==", "1"]],
        plugins: { "ip-restriction": { blacklist: ["10.0.0.0/8"] } },
      },
    })
  })

  it("leaves out the conditions that are not set", () => {
    const r = flowFromForm({ ...emptyFlowForm(), id: "all" })
    expect(r).toEqual({
      ok: true,
      flow: { id: "all", stage: "pre", priority: 0, status: 1, plugins: {} },
    })
  })

  it("reports invalid fields", () => {
    const bad = (patch: Partial<ReturnType<typeof emptyFlowForm>>) =>
      flowFromForm({ ...emptyFlowForm(), id: "f", ...patch })
    expect(bad({ id: "" })).toEqual({ ok: false, field: "id" })
    expect(bad({ id: "with space" })).toEqual({ ok: false, field: "id" })
    expect(bad({ priority: "1.5" })).toEqual({ ok: false, field: "priority" })
    expect(bad({ uris: "no-slash" })).toEqual({ ok: false, field: "uris" })
    expect(bad({ plugins: "{" })).toEqual({ ok: false, field: "plugins" })
    expect(bad({ plugins: "[]" })).toEqual({ ok: false, field: "plugins" })
    expect(bad({ vars: '"x"' })).toEqual({ ok: false, field: "vars" })
  })

  it("round-trips through the form", () => {
    const flow: PlatformFlow = {
      id: "f",
      name: "F",
      stage: "post",
      priority: 3,
      status: 1,
      uris: ["/a/*"],
      methods: ["GET"],
      vars: [["arg_a", "==", "1"]],
      plugins: { cors: {} },
    }
    expect(flowFromForm(formFromFlow(flow))).toEqual({ ok: true, flow })
  })
})

describe("usePlatformFlowStore", () => {
  beforeEach(() => {
    usePlatformFlowStore.setState({ flows: [], loading: false })
    vi.mocked(api.listPlatformFlows).mockReset()
    vi.mocked(api.savePlatformFlow).mockReset()
    vi.mocked(api.createPlatformFlow).mockReset()
    vi.mocked(api.deletePlatformFlow).mockReset()
  })

  it("fetches, saves and deletes flows", async () => {
    vi.mocked(api.listPlatformFlows).mockResolvedValue({
      list: [{ id: "a", plugins: {} }],
      total: 1,
    })
    await usePlatformFlowStore.getState().fetchFlows()
    expect(usePlatformFlowStore.getState().flows.map((f) => f.id)).toEqual(["a"])

    vi.mocked(api.savePlatformFlow).mockResolvedValue({ id: "a", name: "A", plugins: {} })
    await usePlatformFlowStore.getState().saveFlow({ id: "a", name: "A", plugins: {} })
    vi.mocked(api.savePlatformFlow).mockResolvedValue({ id: "b", plugins: {} })
    await usePlatformFlowStore.getState().saveFlow({ id: "b", plugins: {} })
    expect(usePlatformFlowStore.getState().flows).toEqual([
      { id: "a", name: "A", plugins: {} },
      { id: "b", plugins: {} },
    ])

    // a new flow is created, never written over one with its id
    vi.mocked(api.createPlatformFlow).mockResolvedValue({ id: "c", plugins: {} })
    await usePlatformFlowStore.getState().createFlow({ id: "c", plugins: {} })
    expect(api.createPlatformFlow).toHaveBeenCalledWith({ id: "c", plugins: {} })
    expect(usePlatformFlowStore.getState().flows.map((f) => f.id)).toEqual(["a", "b", "c"])
    usePlatformFlowStore.setState((s) => ({ flows: s.flows.filter((f) => f.id !== "c") }))

    vi.mocked(api.deletePlatformFlow).mockResolvedValue(undefined)
    await usePlatformFlowStore.getState().deleteFlow("a")
    expect(api.deletePlatformFlow).toHaveBeenCalledWith("a")
    expect(usePlatformFlowStore.getState().flows.map((f) => f.id)).toEqual(["b"])
  })
})

describe("the platform's flow", () => {
  it("is told by its mark", async () => {
    const { isSystemFlow } = await import("@/lib/platform-flows")
    expect(isSystemFlow({ id: "fuseone_platform", system: true, plugins: {} })).toBe(true)
    expect(isSystemFlow({ id: "global-1", plugins: {} })).toBe(false)
    expect(isSystemFlow({ id: "mine", system: false, plugins: {} })).toBe(false)
  })
})
