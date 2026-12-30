// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { toast } from "sonner"
import { api } from "@/lib/api-client"
import type { ApiToken, CreatedApiToken } from "@/types/api-token"

// The API tokens of one owner, as listed: never a token's secret, which
// the creation dialog alone holds, until it is closed.
interface ApiTokenState {
  /** Whose tokens these are: null for the caller's own. */
  ownerId: string | null
  tokens: ApiToken[]
  loading: boolean
  /** Lists ownerId's tokens, null for the caller's own. */
  load: (ownerId: string | null) => Promise<void>
  /** Adds a token just created, without its secret. */
  added: (created: CreatedApiToken) => void
  /** Revokes a token, and keeps the server's answer. */
  revoke: (id: string) => Promise<ApiToken>
}

// Counts loads, so the answer for an owner left behind is not shown.
let loads = 0

function withoutSecret(created: CreatedApiToken): ApiToken {
  // eslint-disable-next-line @typescript-eslint/no-unused-vars
  const { token: _secret, ...listed } = created
  return listed
}

export const useApiTokenStore = create<ApiTokenState>()((set, get) => ({
  ownerId: null,
  tokens: [],
  loading: false,

  load: async (ownerId) => {
    const load = ++loads
    set({ ownerId, loading: true, ...(get().ownerId === ownerId ? {} : { tokens: [] }) })
    try {
      const tokens = await api.listApiTokens(ownerId ?? undefined)
      if (load === loads) set({ tokens, loading: false })
    } catch (err) {
      if (load !== loads) return
      set({ loading: false })
      toast.error(err instanceof Error ? err.message : String(err))
    }
  },

  added: (created) => {
    const token = withoutSecret(created)
    set((s) => ({ tokens: [token, ...s.tokens.filter((t) => t.id !== token.id)] }))
  },

  revoke: async (id) => {
    const revoked = await api.revokeApiToken(id)
    set((s) => ({ tokens: s.tokens.map((t) => (t.id === revoked.id ? revoked : t)) }))
    return revoked
  },
}))
