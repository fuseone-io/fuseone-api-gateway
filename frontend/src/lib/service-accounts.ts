// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { ApiToken } from "@/types/api-token"
import type { ServiceAccount, UpdateServiceAccountRequest } from "@/types/service-account"

export const SERVICE_ACCOUNT_USERNAME_MAX = 0
export const SERVICE_ACCOUNT_DISPLAY_NAME_MAX = 0
export const SERVICE_ACCOUNT_DESCRIPTION_MAX = 0
export const SERVICE_TOKEN_REFUSED: readonly string[] = []

export function accountChanges(
  _account: ServiceAccount,
  _draft: { display_name: string; description: string; role_id: string },
): UpdateServiceAccountRequest | null {
  return null
}

export function serviceTokenPermissions(_issuer: readonly string[], _role: readonly string[]): string[] {
  return []
}

export function liveTokens(_tokens: readonly ApiToken[]): number {
  return 0
}

export function tooLong(_value: string, _max: number): boolean {
  return false
}

export function accountErrorKey(_err: unknown): string | null {
  return null
}
