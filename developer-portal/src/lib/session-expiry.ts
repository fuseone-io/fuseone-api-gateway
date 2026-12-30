// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client";

import { useCallback } from "react";
import { ApiError } from "@/lib/api-client";
import { useAuthStore } from "@/stores/auth-store";

// Only a 401 from a signed-in operation ends the session. A delayed
// response must not sign out someone who has since signed in again.
export function useSessionExpiry() {
  const { token } = useAuthStore();
  return useCallback((err: unknown) => {
    if (!(err instanceof ApiError) || err.status !== 401) return false;
    const session = useAuthStore.getState();
    if (token !== session.token) return false;
    session.logout();
    return true;
  }, [token]);
}
