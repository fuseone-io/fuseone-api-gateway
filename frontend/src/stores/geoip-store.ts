// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import type { GeoipSettingsInput, GeoipView } from "@/types/geoip"

/** The GeoIP database setup: one for the installation, not per environment. */
interface GeoipState {
  view: GeoipView | null
  comparisonUnavailable: boolean
  loading: boolean
  refreshing: boolean

  fetch: () => Promise<void>
  save: (input: GeoipSettingsInput) => Promise<void>
  /** Downloads now if MaxMind has a newer database; whether it did. */
  refresh: () => Promise<boolean>
}

// Only the latest request can publish a view. Each action also owns
// its loading flag, so an older poll cannot end a newer poll's spinner.
let latest = 0
let latestFetch = 0
let latestRefresh = 0

export const useGeoipStore = create<GeoipState>((set) => ({
  view: null,
  comparisonUnavailable: false,
  loading: false,
  refreshing: false,

  fetch: async () => {
    const request = ++latest
    latestFetch = request
    set({ loading: true })
    try {
      const view = await api.getGeoip()
      if (request === latest) set({ view, comparisonUnavailable: false })
    } catch (error) {
      // A failed poll leaves no current comparison for Data Planes.
      // Keep the last settings so an open form retains the user's edits.
      if (request === latest) set({ comparisonUnavailable: true })
      throw error
    } finally {
      if (request === latestFetch) set({ loading: false })
    }
  },

  save: async (input) => {
    const request = ++latest
    const view = await api.saveGeoip(input)
    if (request === latest) set({ view, comparisonUnavailable: false })
  },

  refresh: async () => {
    const request = ++latest
    latestRefresh = request
    set({ refreshing: true })
    try {
      const view = await api.refreshGeoip()
      if (request === latest) set({ view, comparisonUnavailable: false })
      return !!view.changed
    } finally {
      if (request === latestRefresh) set({ refreshing: false })
    }
  },
}))
