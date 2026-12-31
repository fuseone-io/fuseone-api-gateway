// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { create } from "zustand"
import type { ApiToken } from "@/types/api-token"
import type { ServiceAccount } from "@/types/service-account"

interface ServiceAccountState {
  accounts: ServiceAccount[]
  tokens: ApiToken[]
  reset: () => void
}

export const useServiceAccountStore = create<ServiceAccountState>()((set) => ({
  accounts: [],
  tokens: [],
  reset: () => set({ accounts: [], tokens: [] }),
}))
