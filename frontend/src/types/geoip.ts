// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

/** How the control plane gets the GeoIP database it streams to every
 * data plane: a MaxMind edition, downloaded with the account's license key. */
export interface GeoipSettings {
  enabled: boolean
  edition: string
  account_id: string
  /** A license key is kept (sealed); the key itself is never sent back. */
  license_key_set: boolean
  refresh_hours: number
  last_check_at: string | null
  /** Why the last download failed; empty when it did not. */
  last_error: string
  updated_at: string
}

/** The database the control plane streams. */
export interface GeoipDatabase {
  edition: string
  /** MaxMind's release, e.g. 20261222. */
  version: string
  sha256: string
  size: number
  fetched_at: string
}

export interface GeoipView {
  settings: GeoipSettings
  database: GeoipDatabase | null
  editions: string[]
  /** Whether a license key can be kept (GATEWAY_CONFIG_KEY is set). */
  sealing: boolean
  /** After a refresh: whether a newer database was downloaded. */
  changed?: boolean
}

export interface GeoipSettingsInput {
  enabled: boolean
  edition: string
  account_id: string
  /** Empty keeps the key stored. */
  license_key?: string
  refresh_hours: number
}

/** The GeoIP database a data plane reports it uses. */
export interface GeoipInUse {
  type: string
  build_epoch: number
  sha256: string
}
