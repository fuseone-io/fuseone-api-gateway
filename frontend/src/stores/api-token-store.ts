// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import type { ApiToken, CreatedApiToken } from "@/types/api-token"

interface ApiTokenState {
  ownerId: string | null
  tokens: ApiToken[]
  loading: boolean
  failed: boolean
  /** Omit the owner on the wire for self, but keep the actual account id locally. */
  load: (ownerId: string | null, selfId?: string) => Promise<void>
  added: (created: CreatedApiToken) => void
  revoke: (id: string) => Promise<ApiToken>
}

// Only the latest list can commit. Preserve writes completed since it started,
// including a revocation of a token that did not appear in the previous list.
let pending: Map<string, ApiToken> | null = null

export const useApiTokenStore = create<ApiTokenState>()((set, get) => ({
  ownerId: null,
  tokens: [],
  loading: false,
  failed: false,

  load: async (ownerId, selfId) => {
    const changes = new Map<string, ApiToken>()
    pending = changes
    set({ ownerId: ownerId ?? selfId ?? null, tokens: [], loading: true, failed: false })
    try {
      const list = await api.listApiTokens(ownerId ?? undefined)
      if (pending !== changes) return
      pending = null
      const rows = list.map((token) => {
        const changed = changes.get(token.id)
        changes.delete(token.id)
        return changed ?? token
      })
      set({ tokens: [...Array.from(changes.values()).reverse(), ...rows], loading: false })
    } catch {
      if (pending !== changes) return
      pending = null
      set({ loading: false, failed: true })
    }
  },

  added: (created) => {
    const { ownerId } = get()
    if (ownerId && created.owner_id !== ownerId) return
    // eslint-disable-next-line @typescript-eslint/no-unused-vars
    const { token: _secret, ...listed } = created
    pending?.set(listed.id, listed)
    set((s) => ({ tokens: [listed, ...s.tokens.filter((t) => t.id !== listed.id)] }))
  },

  revoke: async (id) => {
    const revoked = await api.revokeApiToken(id)
    const { ownerId } = get()
    if (ownerId && revoked.owner_id !== ownerId) return revoked
    pending?.set(revoked.id, revoked)
    set((s) => ({ tokens: s.tokens.map((t) => (t.id === revoked.id ? revoked : t)) }))
    return revoked
  },
}))
