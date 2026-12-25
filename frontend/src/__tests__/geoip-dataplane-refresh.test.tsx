// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import DataPlanesPage from "@/app/(dashboard)/data-planes/page"
import { api } from "@/lib/api-client"
import type { GeoipView } from "@/types/geoip"

const poll = vi.hoisted(() => vi.fn().mockResolvedValue(undefined))
vi.mock("@/stores/data-plane-store", () => ({
  useDataPlaneStore: () => ({ dataPlanes: [{
    id: "dp1", name: "dp1", cert_expires_at: "2099-01-01T00:00:00Z",
    geoip: { type: "GeoLite2-City", build_epoch: 1, sha256: "aa" },
  }], revision: 1, loading: false, fetchDataPlanes: poll }),
}))
vi.mock("@/lib/api-client", () => ({ api: { getGeoip: vi.fn() } }))
vi.mock("next-intl", () => ({ useLocale: () => "en", useTranslations: () => (key: string) => key }))

afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.clearAllMocks()
})

it.each(["manual", "timer"])("reloads the reference database on %s refresh", async (mode) => {
  vi.useFakeTimers()
  vi.mocked(api.getGeoip).mockResolvedValue({ database: null } as GeoipView)
  await act(async () => { render(<DataPlanesPage />) })
  expect(api.getGeoip).toHaveBeenCalledTimes(1)
  await act(async () => {
    if (mode === "timer") await vi.advanceTimersByTimeAsync(30_000)
    else fireEvent.click(screen.getByRole("button", { name: "refresh" }))
  })
  expect(poll).toHaveBeenCalledTimes(2)
  expect(api.getGeoip).toHaveBeenCalledTimes(2)
})

it("stops comparing with a previous database when the latest lookup fails and recovers on success", async () => {
  const db = (sha256: string) => ({ database: { sha256 } } as GeoipView)
  vi.mocked(api.getGeoip)
    .mockResolvedValueOnce(db("aa"))
    .mockRejectedValueOnce(new Error("settings:read unavailable"))
    .mockResolvedValueOnce(db("bb"))
  await act(async () => { render(<DataPlanesPage />) })
  expect(screen.getByText("current")).toBeTruthy()
  const reload = () => act(async () => { fireEvent.click(screen.getByRole("button", { name: "refresh" })) })
  await reload()
  expect(screen.queryByText("current")).toBeNull()
  expect(screen.getByText("own")).toBeTruthy()
  await reload()
  expect(screen.getByText("outdated")).toBeTruthy()
})
