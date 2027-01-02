// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { ApiError } from "@/lib/api-client"

const ERROR_KEYS: Readonly<Record<string, string>> = {
  PLAN_SNAPSHOT_TOO_LARGE: "errors.snapshotTooLarge",
}

/** The apiPlans message key of a refusal the server names, or null for any other. */
export function planErrorKey(err: unknown): string | null {
  return err instanceof ApiError && err.code ? (ERROR_KEYS[err.code] ?? null) : null
}

/** What to tell of a failed plans write: the named refusal, or the server's words. */
export function planErrorText(err: unknown, t: (key: string) => string): string {
  const key = planErrorKey(err)
  if (key) return t(key)
  return err instanceof Error ? err.message : String(err)
}
