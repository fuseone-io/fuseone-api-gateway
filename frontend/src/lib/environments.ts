// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { Environment } from "@/types/environment"

/** Global policies are platform flows: an unconditional pre flow runs where
 * a global rule did. Until the active environment loads there is nothing to
 * show. */
export function globalPoliciesAreFlows(env: Partial<Environment> | undefined): boolean {
  return !!env
}

export function canSaveEnvironment(form: { name: string }): boolean {
  return form.name.trim() !== ""
}
