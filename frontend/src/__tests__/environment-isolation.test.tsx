// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, beforeEach, vi } from "vitest"
import { useEffect, useState } from "react"
import { act, render, screen } from "@testing-library/react"
import { api } from "@/lib/api-client"
import { quietEnvironmentChanges } from "@/lib/environment-toasts"
import { activeEnvironmentId, EnvironmentChangedError } from "@/lib/active-environment"
import { useEnvironmentStore } from "@/stores/environment-store"
import { usePlatformFlowStore } from "@/stores/platform-flow-store"
import { useSecretManagerStore } from "@/stores/secret-manager-store"
import { useDataPlaneStore } from "@/stores/data-plane-store"
import { useWafProfileStore } from "@/stores/waf-profile-store"
import { EnvironmentScope } from "@/components/environment-scope"

/** A fetch whose answers the test releases one by one. */
function controlledFetch({ honoursAbort = true } = {}) {
  const calls: {
    headers: Record<string, string>
    signal?: AbortSignal
    answer: (body: unknown) => void
  }[] = []
  vi.stubGlobal(
    "fetch",
    vi.fn((_url: string, init: RequestInit) => {
      return new Promise((resolve, reject) => {
        // like the browser: an aborted request rejects with the signal's reason
        if (honoursAbort) init.signal?.addEventListener("abort", () => reject(init.signal?.reason))
        calls.push({
          headers: init.headers as Record<string, string>,
          signal: init.signal ?? undefined,
          answer: (body) => resolve(new Response(JSON.stringify(body), { status: 200 })),
        })
      })
    }),
  )
  return calls
}

const settled = () => new Promise((r) => setTimeout(r, 0))

beforeEach(() => {
  vi.unstubAllGlobals()
  const storage = new Map<string, string>()
  vi.stubGlobal("localStorage", {
    getItem: (k: string) => storage.get(k) ?? null,
    setItem: (k: string, v: string) => storage.set(k, v),
    removeItem: (k: string) => storage.delete(k),
  })
  useEnvironmentStore.getState().setActiveEnvironment("env-a")
  usePlatformFlowStore.setState({ flows: [], loading: false })
  useSecretManagerStore.setState({ managers: [], loading: false })
  useDataPlaneStore.setState({ dataPlanes: [], revision: 0, loading: false })
})

describe("requests", () => {
  it("carry this tab's environment, whatever another tab chose", async () => {
    const calls = controlledFetch()
    // another tab switched to B: the cookie changes, this tab still shows A
    document.cookie = "active_environment_id=env-b; path=/"
    api.listPlatformFlows().catch(() => {}) // cancelled by the next test's switch
    expect(calls[0].headers["X-Environment-ID"]).toBe("env-a")
    expect(activeEnvironmentId()).toBe("env-a")
  })

  it("still in flight at a switch are cancelled, with an error callers can tell apart", async () => {
    const calls = controlledFetch()
    const reading = api.listPlatformFlows()
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    expect(calls[0].signal?.aborted).toBe(true)
    await expect(reading).rejects.toBeInstanceOf(EnvironmentChangedError)
  })

  it("answered after a switch are refused, even once the tab is back", async () => {
    // a fetch that answers anyway, as one already answered would
    const calls = controlledFetch({ honoursAbort: false })
    const reading = api.listPlatformFlows()
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    useEnvironmentStore.getState().setActiveEnvironment("env-a")
    calls[0].answer({ data: { list: [{ id: "old" }], total: 1 } })
    await expect(reading).rejects.toBeInstanceOf(EnvironmentChangedError)
  })
})

describe("switching environment", () => {
  it("empties the lists of the one left", () => {
    usePlatformFlowStore.setState({ flows: [{ id: "orders" } as never] })
    useSecretManagerStore.setState({ managers: [{ id: "vault/prod" } as never] })
    useDataPlaneStore.setState({ dataPlanes: [{ name: "edge" } as never], revision: 9 })
    useWafProfileStore.setState({
      profiles: [{ id: "public" }],
      routes: [{ id: "r", label: "r", detail: "" }],
      services: [{ id: "s", label: "s", detail: "" }],
    })

    useEnvironmentStore.getState().setActiveEnvironment("env-b")

    expect(usePlatformFlowStore.getState().flows).toEqual([])
    expect(useSecretManagerStore.getState().managers).toEqual([])
    expect(useDataPlaneStore.getState().dataPlanes).toEqual([])
    expect(useDataPlaneStore.getState().revision).toBe(0)
    const waf = useWafProfileStore.getState()
    expect([waf.profiles, waf.routes, waf.services]).toEqual([[], [], []])
  })

  it("does not let a list read in A fill B", async () => {
    const calls = controlledFetch()
    const fetching = usePlatformFlowStore.getState().fetchFlows()
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    calls[0].answer({ data: { list: [{ id: "from-a" }], total: 1 } })
    await settled()
    expect(usePlatformFlowStore.getState().flows).toEqual([])
    void fetching
  })

  it("does not let a read from before A → B → A replace a newer one", async () => {
    const calls = controlledFetch()
    const first = usePlatformFlowStore.getState().fetchFlows()
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    useEnvironmentStore.getState().setActiveEnvironment("env-a")
    const second = usePlatformFlowStore.getState().fetchFlows()
    calls[1].answer({ data: { list: [{ id: "new" }], total: 1 } })
    await second
    calls[0].answer({ data: { list: [{ id: "old" }], total: 1 } })
    await first // the old read settles, quietly
    expect(usePlatformFlowStore.getState().flows).toEqual([{ id: "new" }])
    expect(usePlatformFlowStore.getState().loading).toBe(false)
  })

  it("keeps the latest of two reads in the same environment", async () => {
    const calls = controlledFetch()
    const first = usePlatformFlowStore.getState().fetchFlows()
    const second = usePlatformFlowStore.getState().fetchFlows()
    calls[1].answer({ data: { list: [{ id: "new" }], total: 1 } })
    await second
    calls[0].answer({ data: { list: [{ id: "old" }], total: 1 } })
    await first
    expect(usePlatformFlowStore.getState().flows).toEqual([{ id: "new" }])
  })

  it("does not keep the new environment loading because of the old read", async () => {
    const calls = controlledFetch()
    const first = usePlatformFlowStore.getState().fetchFlows()
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    const second = usePlatformFlowStore.getState().fetchFlows()
    await first
    expect(usePlatformFlowStore.getState().loading).toBe(true)
    calls[1].answer({ data: { list: [{ id: "in-b" }], total: 1 } })
    await second
    expect(usePlatformFlowStore.getState().loading).toBe(false)
    expect(usePlatformFlowStore.getState().flows).toEqual([{ id: "in-b" }])
  })

  it("does not show the cancelled reads as errors", () => {
    const shown: unknown[] = []
    const fake = { error: (message: unknown) => shown.push(message) }
    quietEnvironmentChanges(fake)
    // what the pages do with a failure
    fake.error(new EnvironmentChangedError().message)
    fake.error("Route not found")
    expect(shown).toEqual(["Route not found"])
  })

  it("starts the page over: open dialogs and forms are gone", () => {
    let mounts = 0
    function Page() {
      const [draft, setDraft] = useState("")
      useEffect(() => {
        mounts++
        setDraft("edited in A")
      }, [])
      return <p>{draft || "fresh"}</p>
    }
    render(
      <EnvironmentScope>
        <Page />
      </EnvironmentScope>,
    )
    expect(screen.getByText("edited in A")).toBeInTheDocument()
    act(() => useEnvironmentStore.getState().setActiveEnvironment("env-b"))
    expect(mounts).toBe(2)
  })
})
