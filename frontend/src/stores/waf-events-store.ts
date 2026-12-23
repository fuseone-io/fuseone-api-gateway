// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import { isEnvironmentChange, latestOnly, onEnvironmentChange } from "@/lib/active-environment"
import { DEFAULT_WAF_FILTERS, wafEventsQuery, type WafEventFilters } from "@/lib/waf-events"
import type { LogRecord } from "@/types/logs"

interface WafEventsState {
  /** Kept across navigation: the tab opens on the last search. */
  filters: WafEventFilters
  records: LogRecord[]
  nextCursor: string | null
  loading: boolean
  error: string | null

  setFilters: (patch: Partial<WafEventFilters>) => void
  /** A first page with the current filters. */
  search: () => Promise<void>
  /** The page after the last one. */
  loadMore: () => Promise<void>
}

const reads = latestOnly()

export const useWafEventsStore = create<WafEventsState>((set, get) => {
  const run = async (more: boolean) => {
    const current = reads()
    const cursor = more ? get().nextCursor : null
    if (more && !cursor) return
    set({ loading: true, error: null })
    try {
      const page = await api.searchLogs(wafEventsQuery(get().filters, Date.now(), cursor ?? undefined))
      if (!current()) return
      set({
        records: more ? [...get().records, ...page.records] : page.records,
        nextCursor: page.next_cursor,
      })
    } catch (err) {
      if (current() && !isEnvironmentChange(err)) {
        set({ error: err instanceof Error ? err.message : String(err) })
      }
    } finally {
      if (current()) set({ loading: false })
    }
  }
  return {
    filters: DEFAULT_WAF_FILTERS,
    records: [],
    nextCursor: null,
    loading: false,
    error: null,
    setFilters: (patch) => set({ filters: { ...get().filters, ...patch } }),
    search: () => run(false),
    loadMore: () => run(true),
  }
})

// The events belong to the environment left; the filters stay.
onEnvironmentChange(() => useWafEventsStore.setState({ records: [], nextCursor: null, loading: false, error: null }))
