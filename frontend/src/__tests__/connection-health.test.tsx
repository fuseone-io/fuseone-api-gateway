// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, beforeEach, vi } from "vitest"
import { render, screen } from "@testing-library/react"
import { NextIntlClientProvider } from "next-intl"
import messages from "@/i18n/messages/en.json"
import type { Environment, GatewayHealth } from "@/types/environment"

vi.mock("@/lib/api-client", () => ({
  api: { getEnvironmentHealth: vi.fn(), testEnvironmentConnection: vi.fn() },
}))

import { api } from "@/lib/api-client"
import ConnectionContent from "@/app/(dashboard)/settings/connection/page"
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
})
