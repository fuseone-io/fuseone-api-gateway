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

export const useGeoipStore = create<GeoipState>((set) => ({
  view: null,
  loading: false,
  refreshing: false,

  fetch: async () => {
    set({ loading: true })
    try {
      set({ view: await api.getGeoip() })
    } finally {
      set({ loading: false })
    }
  },

  save: async (input) => {
    set({ view: await api.saveGeoip(input) })
  },

  refresh: async () => {
    set({ refreshing: true })
    try {
      const view = await api.refreshGeoip()
      set({ view })
      return !!view.changed
    } finally {
      set({ refreshing: false })
    }
  },
}))
