// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { GeoipDatabase, GeoipInUse, GeoipSettingsInput } from "@/types/geoip"

/** How a data plane's GeoIP database compares with the control plane's:
 * the same, another one, or no comparison (the control plane keeps none,
 * or this user cannot read it), or no database at all. The report names
 * no origin: "another" may be an older download or a file of its own. */
export type GeoipState = "current" | "outdated" | "own" | "none"

export function geoipOf(inUse: GeoipInUse | undefined, current: GeoipDatabase | null): GeoipState {
  if (!inUse?.sha256) return "none"
  if (!current) return "own"
  return inUse.sha256 === current.sha256 ? "current" : "outdated"
}

/** The build day of a database (UTC), from its metadata's epoch. */
export const geoipBuildDate = (epoch: number) => new Date(epoch * 1000).toISOString().slice(0, 10)

export interface GeoipForm {
  enabled: boolean
  edition: string
  account_id: string
  license_key: string
  refresh_hours: string
}

export type GeoipFormResult =
  | { ok: true; input: GeoipSettingsInput }
  | { ok: false; field: "account_id" | "refresh_hours" }

export function geoipSettingsInput(form: GeoipForm): GeoipFormResult {
  const account = form.account_id.trim()
  if (account && !/^[0-9]{1,12}$/.test(account)) return { ok: false, field: "account_id" }
  const hours = Number(form.refresh_hours)
  if (!/^[0-9]+$/.test(form.refresh_hours.trim()) || hours < 1 || hours > 720)
    return { ok: false, field: "refresh_hours" }
  const input: GeoipSettingsInput = { enabled: form.enabled, edition: form.edition, account_id: account, refresh_hours: hours }
  const key = form.license_key.trim()
  if (key) input.license_key = key
  return { ok: true, input }
}
