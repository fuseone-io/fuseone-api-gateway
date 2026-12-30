// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import type { ApiToken, CreatedApiToken } from "@/types/api-token"

// Stub: replaced by the implementation.
interface ApiTokenState {
  ownerId: string | null
  tokens: ApiToken[]
  loading: boolean
  load: (ownerId: string | null) => Promise<void>
  added: (created: CreatedApiToken) => void
  revoke: (id: string) => Promise<ApiToken>
}

export const useApiTokenStore = create<ApiTokenState>()(() => ({
  ownerId: null,
  tokens: [],
  loading: false,
  load: async () => {},
  added: () => {},
  revoke: async () => {
    throw new Error("not implemented")
  },
}))
