// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, beforeEach, vi } from "vitest"
import { EnvironmentChangedError, setActiveEnvironmentId } from "@/lib/active-environment"
import type { GatewayHealth } from "@/types/environment"

vi.mock("@/lib/api-client", () => ({
  api: { getEnvironmentHealth: vi.fn() },
}))

import { api } from "@/lib/api-client"
import { useGatewayHealthStore } from "@/stores/gateway-health-store"

const gw = (requests: number): GatewayHealth => ({
  available: true,
  engine: "fuseone-gw",
  total_requests: requests,
  gw: {
    total_requests: requests,
    server_errors: 0,
    control_plane_revision: 3,
    reload_errors: 0,
    stream_connections: 0,
    logstore_pending: 0,
  },
})

function deferred<T>() {
  let resolve!: (v: T) => void
  let reject!: (e: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

describe("useGatewayHealthStore", () => {
  beforeEach(() => {
    useGatewayHealthStore.setState({ byEnvironment: {} })
    vi.mocked(api.getEnvironmentHealth).mockReset()
  })

  it("keeps each environment's health apart", async () => {
    vi.mocked(api.getEnvironmentHealth).mockImplementation(async (id: string) => gw(id === "a" ? 1 : 2))
    const { fetchHealth } = useGatewayHealthStore.getState()
    await Promise.all([fetchHealth("a"), fetchHealth("b")])
    const by = useGatewayHealthStore.getState().byEnvironment
    expect(by.a.data?.total_requests).toBe(1)
    expect(by.b.data?.total_requests).toBe(2)
    expect(by.a.loading).toBe(false)
  })

  it("says why when the health cannot be read", async () => {
    vi.mocked(api.getEnvironmentHealth).mockRejectedValue(new Error("boom"))
    await useGatewayHealthStore.getState().fetchHealth("a")
    const s = useGatewayHealthStore.getState().byEnvironment.a
    expect(s.loading).toBe(false)
    expect(s.data).toEqual({ available: false, message: "boom" })
  })

  it("drops an answer cut short by an environment switch", async () => {
    vi.mocked(api.getEnvironmentHealth).mockResolvedValueOnce(gw(5))
    await useGatewayHealthStore.getState().fetchHealth("a")
    vi.mocked(api.getEnvironmentHealth).mockRejectedValueOnce(new EnvironmentChangedError())
    await useGatewayHealthStore.getState().fetchHealth("a")
    const s = useGatewayHealthStore.getState().byEnvironment.a
    expect(s.loading).toBe(false)
    expect(s.data?.total_requests).toBe(5)
  })
})

describe("useGatewayHealthStore: one read at a time", () => {
  beforeEach(() => {
    useGatewayHealthStore.setState({ byEnvironment: {} })
    vi.mocked(api.getEnvironmentHealth).mockReset()
  })

  it("joins a read under way instead of starting another", async () => {
    const pending = deferred<GatewayHealth>()
    vi.mocked(api.getEnvironmentHealth).mockReturnValue(pending.promise)
    const { fetchHealth } = useGatewayHealthStore.getState()
    const a = fetchHealth("a")
    const b = fetchHealth("a")
    pending.resolve(gw(9))
    await Promise.all([a, b])
    expect(api.getEnvironmentHealth).toHaveBeenCalledTimes(1)
    expect(useGatewayHealthStore.getState().byEnvironment.a.data?.total_requests).toBe(9)
  })
})

describe("useGatewayHealthStore: across a switch", () => {
  beforeEach(() => {
    useGatewayHealthStore.setState({ byEnvironment: {} })
    vi.mocked(api.getEnvironmentHealth).mockReset()
  })

  // A read cut by a switch is not joined: a new one starts at once, and
  // the old one ending does not touch the new one's state.
  it("starts a new read when the one under way was cut by a switch", async () => {
    setActiveEnvironmentId("a")
    const cut = deferred<GatewayHealth>()
    const fresh = deferred<GatewayHealth>()
    vi.mocked(api.getEnvironmentHealth).mockReturnValueOnce(cut.promise).mockReturnValueOnce(fresh.promise)
    const { fetchHealth } = useGatewayHealthStore.getState()
    const old = fetchHealth("b")
    setActiveEnvironmentId("b")
    const now = fetchHealth("b")
    expect(api.getEnvironmentHealth).toHaveBeenCalledTimes(2)
    cut.reject(new EnvironmentChangedError())
    await old
    expect(useGatewayHealthStore.getState().byEnvironment.b.loading).toBe(true)
    fresh.resolve(gw(222))
    await now
    expect(useGatewayHealthStore.getState().byEnvironment.b).toEqual({ loading: false, data: gw(222) })
    // and one read at a time again
    const again = deferred<GatewayHealth>()
    vi.mocked(api.getEnvironmentHealth).mockReturnValueOnce(again.promise)
    const x = fetchHealth("b")
    const y = fetchHealth("b")
    again.resolve(gw(1))
    await Promise.all([x, y])
    expect(api.getEnvironmentHealth).toHaveBeenCalledTimes(3)
  })
})
