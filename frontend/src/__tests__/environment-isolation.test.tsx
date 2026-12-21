import { describe, it, expect, beforeEach, vi } from "vitest"
import { useEffect, useState } from "react"
import { act, render, screen } from "@testing-library/react"
import { api } from "@/lib/api-client"
import { activeEnvironmentId } from "@/lib/active-environment"
import { useEnvironmentStore } from "@/stores/environment-store"
import { usePlatformFlowStore } from "@/stores/platform-flow-store"
import { useSecretManagerStore } from "@/stores/secret-manager-store"
import { useDataPlaneStore } from "@/stores/data-plane-store"
import { EnvironmentScope } from "@/components/environment-scope"

/** A fetch whose answers the test releases one by one. */
function controlledFetch() {
  const calls: { headers: Record<string, string>; answer: (body: unknown) => void }[] = []
  vi.stubGlobal(
    "fetch",
    vi.fn((_url: string, init: RequestInit) => {
      return new Promise((resolve) => {
        calls.push({
          headers: init.headers as Record<string, string>,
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
    void api.listPlatformFlows()
    expect(calls[0].headers["X-Environment-ID"]).toBe("env-a")
    expect(activeEnvironmentId()).toBe("env-a")
  })

  it("answered after a switch are dropped", async () => {
    const calls = controlledFetch()
    let done = false
    api.listPlatformFlows().then(
      () => (done = true),
      () => (done = true),
    )
    useEnvironmentStore.getState().setActiveEnvironment("env-b")
    calls[0].answer({ data: { list: [{ id: "from-a" }], total: 1 } })
    await settled()
    expect(done).toBe(false)
  })
})

describe("switching environment", () => {
  it("empties the lists of the one left", () => {
    usePlatformFlowStore.setState({ flows: [{ id: "orders" } as never] })
    useSecretManagerStore.setState({ managers: [{ id: "vault/prod" } as never] })
    useDataPlaneStore.setState({ dataPlanes: [{ name: "edge" } as never], revision: 9 })

    useEnvironmentStore.getState().setActiveEnvironment("env-b")

    expect(usePlatformFlowStore.getState().flows).toEqual([])
    expect(useSecretManagerStore.getState().managers).toEqual([])
    expect(useDataPlaneStore.getState().dataPlanes).toEqual([])
    expect(useDataPlaneStore.getState().revision).toBe(0)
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
