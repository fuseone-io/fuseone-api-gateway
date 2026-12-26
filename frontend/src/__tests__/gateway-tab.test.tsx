// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, beforeEach, afterEach, vi } from "vitest"
import { act, render } from "@testing-library/react"
import { NextIntlClientProvider } from "next-intl"
import messages from "@/i18n/messages/en.json"
import type { DataPlane } from "@/types/data-plane"
import type { Environment, GatewayHealth } from "@/types/environment"

vi.mock("@/lib/api-client", () => ({
  api: { getEnvironmentHealth: vi.fn(), listDataPlanes: vi.fn(), revokeDataPlane: vi.fn() },
}))

import { api } from "@/lib/api-client"
import { GatewayTab } from "@/app/(dashboard)/monitoring/gateway-tab"
import { useDataPlaneStore } from "@/stores/data-plane-store"
import { useEnvironmentStore } from "@/stores/environment-store"
import { useGatewayHealthStore } from "@/stores/gateway-health-store"

const T0 = Date.parse("2026-12-23T16:00:00Z")

const plane = (patch: Partial<DataPlane> = {}): DataPlane => ({
  id: "1",
  environment: "prod",
  name: "edge-1",
  cert_serial: "aa",
  cert_expires_at: "2099-12-21T00:00:00Z",
  created_at: new Date(T0 - 86_400_000).toISOString(),
  revoked_at: null,
  last_seen_at: new Date(T0).toISOString(),
  last_revision: 77,
  last_addr: "10.0.0.1:5000",
  version: "0.1.0",
  hostname: "gw-1",
  stream_ports: "",
  applied_revision: 77,
  applied_at: new Date(T0).toISOString(),
  refused_revision: 0,
  apply_error: "",
  ...patch,
})

const gw: GatewayHealth = {
  available: true,
  engine: "fuseone-gw",
  total_requests: 100,
  sources: [{ url: "http://gw:9091/metrics", available: true, engine: "fuseone-gw", latency_ms: 3 }],
  gw: {
    total_requests: 100,
    server_errors: 2,
    control_plane_revision: 77,
    reload_errors: 0,
    stream_connections: 0,
    logstore_pending: 0,
  },
}

function show() {
  return render(
    <NextIntlClientProvider locale="en" timeZone="UTC" messages={messages}>
      <GatewayTab />
    </NextIntlClientProvider>,
  )
}

const tick = (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)))

beforeEach(() => {
  vi.useFakeTimers()
  vi.setSystemTime(T0)
  useEnvironmentStore.setState({
    environments: [{ id: "prod", name: "Production" } as Environment],
    activeEnvironmentId: "prod",
  })
  useGatewayHealthStore.setState({ byEnvironment: {} })
  useDataPlaneStore.setState({ dataPlanes: [], revision: 0, loading: false, error: null, loadedAt: null })
  vi.mocked(api.getEnvironmentHealth).mockReset().mockResolvedValue(gw)
  vi.mocked(api.listDataPlanes).mockReset()
})

afterEach(() => {
  vi.useRealTimers()
})

describe("GatewayTab", () => {
  it("says the data planes could not be read, not that there are none", async () => {
    vi.mocked(api.listDataPlanes).mockRejectedValue(new Error("connection down"))
    const view = show()
    await tick(0)
    expect(view.container.textContent).toContain("connection down")
    expect(view.container.textContent).not.toContain("No data planes registered")
    view.unmount()
  })

  it("does not keep a stale list green", async () => {
    vi.mocked(api.listDataPlanes)
      .mockResolvedValueOnce({ revision: 77, data_planes: [plane()] })
      .mockRejectedValue(new Error("connection down"))
    const view = show()
    await tick(0)
    expect(view.container.textContent).toContain("Connected")
    expect(view.container.textContent).toContain("Serving")
    expect(view.container.textContent).toContain("1 of 1 connected · 1 in sync")

    await tick(5 * 60_000)
    const text = view.container.textContent ?? ""
    expect(text).toContain("connection down")
    expect(text).toContain("Disconnected")
    expect(text).not.toContain("Serving")
    expect(text).toContain("0 of 1 connected · 0 in sync")
    view.unmount()
  })

  it("comes back when the list can be read again", async () => {
    vi.mocked(api.listDataPlanes)
      .mockRejectedValueOnce(new Error("connection down"))
      .mockResolvedValue({ revision: 77, data_planes: [plane()] })
    const view = show()
    await tick(0)
    expect(view.container.textContent).toContain("connection down")
    vi.setSystemTime(T0)
    await tick(30_000)
    vi.mocked(api.listDataPlanes).mockResolvedValue({
      revision: 77,
      data_planes: [plane({ last_seen_at: new Date(Date.now()).toISOString() })],
    })
    await tick(30_000)
    expect(view.container.textContent).not.toContain("connection down")
    expect(view.container.textContent).toContain("Connected")
    view.unmount()
  })

  // A health read slower than the refresh still shows, and only one runs at a time.
  it("shows a slow health read, one at a time", async () => {
    vi.mocked(api.listDataPlanes).mockResolvedValue({ revision: 77, data_planes: [plane()] })
    vi.mocked(api.getEnvironmentHealth).mockImplementation(
      () => new Promise((resolve) => setTimeout(() => resolve(gw), 35_000)),
    )
    const view = show()
    await tick(36_000)
    expect(useGatewayHealthStore.getState().byEnvironment.prod.data?.gw?.total_requests).toBe(100)
    await tick(150_000)
    // 186 s: reads of 35 s, 30 s apart once each ends: at most 3 begun.
    expect(vi.mocked(api.getEnvironmentHealth).mock.calls.length).toBeLessThanOrEqual(3)
    expect(view.container.textContent).toContain("5xx responses")
    view.unmount()
  })

  // A slow data plane list does not hold the metrics back, nor the other way round.
  it("reads the list and the metrics each on its own", async () => {
    vi.mocked(api.listDataPlanes)
      .mockResolvedValueOnce({ revision: 77, data_planes: [plane()] })
      .mockImplementationOnce(
        () => new Promise((resolve) => setTimeout(() => resolve({ revision: 77, data_planes: [plane()] }), 180_000)),
      )
      .mockResolvedValue({ revision: 77, data_planes: [plane()] })
    const view = show()
    await tick(185_000)
    // health every 30 s after each read: 0, 30, 60, ... 180
    expect(vi.mocked(api.getEnvironmentHealth).mock.calls.length).toBeGreaterThanOrEqual(6)
    expect(vi.mocked(api.listDataPlanes).mock.calls.length).toBe(2)
    view.unmount()
  })

  it("shows no environment revision before one was read", async () => {
    vi.mocked(api.listDataPlanes).mockRejectedValue(new Error("connection down"))
    const view = show()
    await tick(0)
    expect(view.container.textContent).not.toContain("Environment revision")
    view.unmount()
  })

  // Figures only where the gateway reports them: no zeros for what is missing.
  it("shows no figures a source did not report", async () => {
    vi.mocked(api.listDataPlanes).mockResolvedValue({ revision: 77, data_planes: [plane()] })
    vi.mocked(api.getEnvironmentHealth).mockResolvedValue({
      available: true,
      engine: "fuseone-gw",
      total_requests: 7,
      sources: [{ url: "http://gw:9091", available: true, engine: "fuseone-gw", latency_ms: 1 }],
    })
    const view = show()
    await tick(0)
    const text = view.container.textContent ?? ""
    expect(text).not.toContain("5xx responses")
    expect(text).toContain("Total Requests")
    view.unmount()
  })

  // The older gateway's panels are gone, even for a report that still
  // carries their fields (a console newer than its backend).
  it("shows none of the older gateway's panels", async () => {
    vi.mocked(api.listDataPlanes).mockResolvedValue({ revision: 77, data_planes: [plane()] })
    vi.mocked(api.getEnvironmentHealth).mockResolvedValue({
      available: true,
      total_requests: 7,
      connections: { active: 3 },
      etcd_reachable: true,
      shared_memory: { capacity_mb: 10, used_mb: 5, free_mb: 5, used_pct: 50 },
    } as unknown as GatewayHealth)
    const view = show()
    await tick(0)
    const text = view.container.textContent ?? ""
    for (const gone of ["Shared Memory", "Connections", "etcd"]) {
      expect(text).not.toContain(gone)
    }
    expect(text).toContain("Total Requests")
    view.unmount()
  })

  it("says when some metrics sources did not answer", async () => {
    vi.mocked(api.listDataPlanes).mockResolvedValue({ revision: 77, data_planes: [plane()] })
    vi.mocked(api.getEnvironmentHealth).mockResolvedValue({
      ...gw,
      partial: true,
      sources: [
        ...gw.sources!,
        { url: "http://gw-2:9091/metrics", available: false, message: "Metrics unreachable", latency_ms: 0 },
      ],
    })
    const view = show()
    await tick(0)
    expect(view.container.textContent).toContain("Partial: 1 of 2 metrics sources answered")
    view.unmount()
  })
})

it("counts only connected data planes as serving with errors, and keeps showing what they reported", async () => {
  const reported = plane({ apply_errors: ["route b: script: timeout_ms"] })
  vi.mocked(api.listDataPlanes)
    .mockResolvedValueOnce({ revision: 77, data_planes: [reported] })
    .mockRejectedValue(new Error("connection down"))
  const view = show()
  await tick(0)
  expect(view.container.textContent).toContain("1 serving with errors")
  await tick(5 * 60_000)
  expect(view.container.textContent).toContain("Disconnected")
  expect(view.container.textContent).toContain("route b: script: timeout_ms")
  expect(view.container.textContent).not.toContain("1 serving with errors")
  view.unmount()
})
