// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen } from "@testing-library/react"
import { afterEach, expect, it, vi } from "vitest"
import DataPlanesPage from "@/app/(dashboard)/data-planes/page"
import { api } from "@/lib/api-client"
import type { GeoipView } from "@/types/geoip"

const poll = vi.hoisted(() => vi.fn().mockResolvedValue(undefined))
vi.mock("@/stores/data-plane-store", () => ({
  useDataPlaneStore: () => ({ dataPlanes: [], revision: 1, loading: false, fetchDataPlanes: poll }),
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
