// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, it, expect, beforeEach, vi } from "vitest"
import { geoipBuildDate, geoipOf, geoipSettingsInput } from "@/lib/geoip"

vi.mock("@/lib/api-client", () => ({
  api: { getGeoip: vi.fn(), saveGeoip: vi.fn(), refreshGeoip: vi.fn() },
}))

import { api } from "@/lib/api-client"
import { useGeoipStore } from "@/stores/geoip-store"
import type { GeoipView } from "@/types/geoip"

const db = { edition: "GeoLite2-City", version: "20261222", sha256: "bb", size: 1, fetched_at: "2026-12-22T00:00:00Z" }

describe("geoipOf", () => {
  it("tells a data plane on the control plane's database from one behind", () => {
    expect(geoipOf({ type: "GeoLite2-City", build_epoch: 1, sha256: "bb" }, db)).toBe("current")
    expect(geoipOf({ type: "GeoLite2-City", build_epoch: 1, sha256: "aa" }, db)).toBe("outdated")
    // its own file, while the control plane keeps none
    expect(geoipOf({ type: "GeoLite2-City", build_epoch: 1, sha256: "aa" }, null)).toBe("own")
    expect(geoipOf({ type: "", build_epoch: 0, sha256: "" }, db)).toBe("none")
    expect(geoipOf(undefined, db)).toBe("none")
  })
  it("dates a build", () => expect(geoipBuildDate(1766361600)).toBe("2025-12-22"))
})

describe("geoipSettingsInput", () => {
  const form = { enabled: true, edition: "GeoLite2-City", account_id: " 123 ", license_key: "", refresh_hours: "24" }
  it("leaves an empty key out, so the one kept stays", () =>
    expect(geoipSettingsInput(form)).toEqual({
      ok: true,
      input: { enabled: true, edition: "GeoLite2-City", account_id: "123", refresh_hours: 24 },
    }))
  it("sends a new key", () =>
    expect(geoipSettingsInput({ ...form, license_key: " k " })).toMatchObject({ ok: true, input: { license_key: "k" } }))
  it("checks the fields", () => {
    expect(geoipSettingsInput({ ...form, account_id: "12a" })).toEqual({ ok: false, field: "account_id" })
    expect(geoipSettingsInput({ ...form, refresh_hours: "0" })).toEqual({ ok: false, field: "refresh_hours" })
    expect(geoipSettingsInput({ ...form, refresh_hours: "1.5" })).toEqual({ ok: false, field: "refresh_hours" })
  })
})

describe("useGeoipStore", () => {
  beforeEach(() => useGeoipStore.setState({ view: null, loading: false, refreshing: false }))
  it("keeps what the server answers", async () => {
    const view = { settings: { enabled: false }, database: db, editions: [], sealing: true } as unknown as GeoipView
    vi.mocked(api.getGeoip).mockResolvedValue(view)
    await useGeoipStore.getState().fetch()
    expect(useGeoipStore.getState().view).toEqual(view)
    vi.mocked(api.refreshGeoip).mockResolvedValue({ ...view, changed: true })
    expect(await useGeoipStore.getState().refresh()).toBe(true)
    expect(useGeoipStore.getState().refreshing).toBe(false)
  })

  it("drops an answer a newer request overtook", async () => {
    const older = { settings: { enabled: false }, database: null, editions: [], sealing: true } as unknown as GeoipView
    const newer = { ...older, database: db } as GeoipView
    let answer: (v: GeoipView) => void = () => {}
    vi.mocked(api.getGeoip).mockReturnValueOnce(new Promise((r) => { answer = r }))
    const slow = useGeoipStore.getState().fetch()
    vi.mocked(api.saveGeoip).mockResolvedValue(newer)
    await useGeoipStore.getState().save({} as never)
    answer(older)
    await slow
    expect(useGeoipStore.getState().view).toEqual(newer)
  })

  it("keeps loading until the latest poll settles", async () => {
    const view = { database: db } as GeoipView
    let answer!: (v: GeoipView) => void
    vi.mocked(api.getGeoip).mockResolvedValueOnce(view).mockReturnValueOnce(new Promise((r) => { answer = r }))
    const older = useGeoipStore.getState().fetch()
    const newer = useGeoipStore.getState().fetch()
    await older
    expect(useGeoipStore.getState().loading).toBe(true)
    answer(view)
    await newer
    expect(useGeoipStore.getState().loading).toBe(false)
  })

  it("ignores a late failure after a successful poll", async () => {
    const view = { database: db } as GeoipView
    let fail!: (e: Error) => void
    vi.mocked(api.getGeoip).mockReturnValueOnce(new Promise((_, reject) => { fail = reject })).mockResolvedValueOnce(view)
    const slow = useGeoipStore.getState().fetch()
    await useGeoipStore.getState().fetch()
    fail(new Error("late"))
    await expect(slow).rejects.toThrow("late")
    expect(useGeoipStore.getState()).not.toMatchObject({ comparisonUnavailable: true })
    expect(useGeoipStore.getState().view).toEqual(view)
  })
})
