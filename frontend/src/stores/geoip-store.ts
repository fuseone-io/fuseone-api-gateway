// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import type { GeoipSettingsInput, GeoipView } from "@/types/geoip"

/** The GeoIP database setup: one for the installation, not per environment. */
interface GeoipState {
  view: GeoipView | null
  loading: boolean
  refreshing: boolean

  fetch: () => Promise<void>
  save: (input: GeoipSettingsInput) => Promise<void>
  /** Downloads now if MaxMind has a newer database; whether it did. */
  refresh: () => Promise<boolean>
}

// Each answer bumps this; one that comes back after a newer request was
// made is dropped, so a slow poll never replaces what a save just showed.
let latest = 0

export const useGeoipStore = create<GeoipState>((set) => ({
  view: null,
  loading: false,
  refreshing: false,

  fetch: async () => {
    const request = ++latest
    set({ loading: true })
    try {
      const view = await api.getGeoip()
      if (request === latest) set({ view })
    } finally {
      set({ loading: false })
    }
  },

  save: async (input) => {
    const request = ++latest
    const view = await api.saveGeoip(input)
    if (request === latest) set({ view })
  },

  refresh: async () => {
    const request = ++latest
    set({ refreshing: true })
    try {
      const view = await api.refreshGeoip()
      if (request === latest) set({ view })
      return !!view.changed
    } finally {
      set({ refreshing: false })
    }
  },
}))
