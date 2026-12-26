// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, beforeEach, vi } from "vitest"
import { act, render, screen, waitFor } from "@testing-library/react"
import { NextIntlClientProvider } from "next-intl"
import messages from "@/i18n/messages/en.json"
import type { Environment, GatewayHealth } from "@/types/environment"

vi.mock("@/lib/api-client", () => ({
  api: { getEnvironmentHealth: vi.fn(), testEnvironmentConnection: vi.fn() },
}))

import { api } from "@/lib/api-client"
import ConnectionContent from "@/app/(dashboard)/settings/connection/page"
import { useGatewayHealthStore } from "@/stores/gateway-health-store"
import { useEnvironmentStore } from "@/stores/environment-store"

const gw: GatewayHealth = {
  available: true,
  engine: "fuseone-gw",
  total_requests: 1234,
  gw: {
    total_requests: 1234,
    server_errors: 56,
    control_plane_revision: 78,
    reload_errors: 0,
    stream_connections: 0,
    logstore_pending: 0,
  },
}

beforeEach(() => {
  useGatewayHealthStore.setState({ byEnvironment: {} })
  useEnvironmentStore.setState({
    environments: [{ id: "prod", name: "Production" } as Environment],
    activeEnvironmentId: "prod",
    fetchEnvironments: vi.fn().mockResolvedValue(undefined),
  })
  vi.mocked(api.getEnvironmentHealth).mockReset().mockResolvedValue(gw)
})

function show() {
  return render(
    <NextIntlClientProvider locale="en" timeZone="UTC" messages={messages}>
      <ConnectionContent />
    </NextIntlClientProvider>,
  )
}

describe("connection settings health", () => {
  // Each environment shows what its data planes report, none of the older
  // gateway's columns (connections, shared memory, its config store).
  it("shows the data planes' figures per environment", async () => {
    const view = show()
    expect(await screen.findByText("1.2K")).toBeTruthy()
    const text = view.container.textContent ?? ""
    expect(text).toContain("5xx responses")
    expect(text).toContain("56")
    expect(text).toContain("78")
    for (const gone of ["etcd", "Memory", "Connections"]) {
      expect(text).not.toContain(gone)
    }
    view.unmount()
  })

  it("shows the reason for a retired endpoint and marks partial totals", async () => {
    const message = "Point this URL at a data plane's /metrics"
    vi.mocked(api.getEnvironmentHealth)
      .mockResolvedValueOnce({ available: false, message })
      .mockResolvedValueOnce({
        ...gw,
        partial: true,
        sources: [
          { url: "http://a/metrics", available: true, latency_ms: 1 },
          { url: "http://b/metrics", available: false, latency_ms: 1, message },
        ],
      })
    const view = show()
    expect(await screen.findByText(message)).toBeTruthy()
    expect(screen.queryByText("1.2K")).toBeNull()
    await act(async () => {
      screen.getByRole("button", { name: "Refresh Health" }).click()
    })
    expect(await screen.findByText("1.2K")).toBeTruthy()
    expect(screen.getByText(/Partial: 1 of 2/)).toBeTruthy()
    view.unmount()
  })

  it("shares the pending health read with monitoring", async () => {
    let finish!: (value: GatewayHealth) => void
    const pending = new Promise<GatewayHealth>((resolve) => {
      finish = resolve
    })
    vi.mocked(api.getEnvironmentHealth).mockReturnValue(pending)
    const read = useGatewayHealthStore.getState().fetchHealth("prod")
    const view = show()
    await screen.findByRole("button", { name: "Refresh Health" })
    await act(async () => {
      finish(gw)
      await read
    })
    await waitFor(() => expect(screen.getByText("1.2K")).toBeTruthy())
    expect(api.getEnvironmentHealth).toHaveBeenCalledTimes(1)
    view.unmount()
  })

  // The active environment shows its metrics endpoint, none of the older
  // gateway's connection fields.
  it("shows no Admin API or control API of the active environment", async () => {
    useEnvironmentStore.setState({
      environments: [{ id: "prod", name: "Production", metrics_url: "http://gw:9091" } as Environment],
    })
    const view = show()
    expect(await screen.findByText("http://gw:9091")).toBeTruthy()
    const text = view.container.textContent ?? ""
    for (const gone of ["Admin API", "Control API"]) {
      expect(text).not.toContain(gone)
    }
    view.unmount()
  })
})
