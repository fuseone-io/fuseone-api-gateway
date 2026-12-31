// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import { api } from "@/lib/api-client"
import type { ApiToken, CreatedApiToken } from "@/types/api-token"
import type { ServiceAccount } from "@/types/service-account"

interface ServiceAccountState {
  accounts: ServiceAccount[]
  loading: boolean
  failed: boolean
  load: () => Promise<void>
  /** An account as the server last answered it, in the list too. */
  upsert: (account: ServiceAccount) => void

  /** The account whose tokens are held. */
  accountId: string | null
  tokens: ApiToken[]
  tokensLoading: boolean
  tokensFailed: boolean
  loadTokens: (accountId: string) => Promise<void>
  /** A new token, listed without its secret. */
  issued: (created: CreatedApiToken) => void
  revokeToken: (accountId: string, tokenId: string) => Promise<ApiToken>

  reset: () => void
}

// Only the latest list, and the latest tokens of the account shown, can
// commit: an answer for an account no longer shown is dropped.
let listing = 0
let tokenListing = 0

const empty = {
  accounts: [] as ServiceAccount[],
  loading: false,
  failed: false,
  accountId: null as string | null,
  tokens: [] as ApiToken[],
  tokensLoading: false,
  tokensFailed: false,
}

export const useServiceAccountStore = create<ServiceAccountState>()((set, get) => ({
  ...empty,

  load: async () => {
    const mine = ++listing
    set({ loading: true, failed: false })
    try {
      const accounts = await api.listServiceAccounts()
      if (mine === listing) set({ accounts, loading: false })
    } catch {
      if (mine === listing) set({ loading: false, failed: true })
    }
  },

  upsert: (account) =>
    set((s) => ({
      accounts: s.accounts.some((a) => a.id === account.id)
        ? s.accounts.map((a) => (a.id === account.id ? account : a))
        : [...s.accounts, account].sort((a, b) => a.username.localeCompare(b.username)),
    })),

  loadTokens: async (accountId) => {
    const mine = ++tokenListing
    set({ accountId, tokens: [], tokensLoading: true, tokensFailed: false })
    try {
      const tokens = await api.listServiceAccountTokens(accountId)
      if (mine !== tokenListing) return
      // Loading cleared the previous rows. Any rows now present were issued
      // after this GET began and may already have been revoked locally.
      set((s) => {
        const recent = new Set(s.tokens.map((token) => token.id))
        return {
          tokens: [...s.tokens, ...tokens.filter((token) => !recent.has(token.id))],
          tokensLoading: false,
        }
      })
    } catch {
      if (mine === tokenListing) set({ tokensLoading: false, tokensFailed: true })
    }
  },

  issued: (created) => {
    if (created.owner_id !== get().accountId) return
    // eslint-disable-next-line @typescript-eslint/no-unused-vars
    const { token: _secret, ...listed } = created
    set((s) => ({ tokens: [listed, ...s.tokens.filter((t) => t.id !== listed.id)] }))
  },

  revokeToken: async (accountId, tokenId) => {
    const revoked = await api.revokeServiceAccountToken(accountId, tokenId)
    if (get().accountId === accountId) {
      set((s) => ({ tokens: s.tokens.map((t) => (t.id === revoked.id ? revoked : t)) }))
    }
    return revoked
  },

  reset: () => {
    listing++
    tokenListing++
    set(empty)
  },
}))
