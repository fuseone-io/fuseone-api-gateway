// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { ApiError } from "@/lib/api-client"
import { grantablePermissions } from "@/lib/api-tokens"
import type { ApiToken } from "@/types/api-token"
import type { ServiceAccount, UpdateServiceAccountRequest } from "@/types/service-account"

// The server's limits (backend/internal/handler/account_limits.go and
// service_account.go), counted in code points once trimmed.
export const SERVICE_ACCOUNT_USERNAME_MAX = 100
export const SERVICE_ACCOUNT_DISPLAY_NAME_MAX = 255
export const SERVICE_ACCOUNT_DESCRIPTION_MAX = 500

/** What no service account's token holds: the server refuses each. */
export const SERVICE_TOKEN_REFUSED: readonly string[] = ["*", "users:write", "service_accounts:write"]

/** Whether value, trimmed, has more than max code points. */
export function tooLong(value: string, max: number): boolean {
  return Array.from(value.trim()).length > max
}

export interface AccountDraft {
  display_name: string
  description: string
  role_id: string
}

/**
 * The fields of draft that differ from the account, trimmed as the server
 * stores them, or null when nothing does: an unchanged field is never sent.
 */
export function accountChanges(account: ServiceAccount, draft: AccountDraft): UpdateServiceAccountRequest | null {
  const changes: UpdateServiceAccountRequest = {}
  const displayName = draft.display_name.trim()
  const description = draft.description.trim()
  if (displayName !== account.display_name) changes.display_name = displayName
  if (description !== account.description) changes.description = description
  if (draft.role_id !== account.role_id) changes.role_id = draft.role_id
  return Object.keys(changes).length > 0 ? changes : null
}

/**
 * What a token for the account can be given: what the issuer's session and
 * current role grant (api_token_grants) and the account's role share,
 * without what manages people or accounts. The server checks it again.
 */
export function serviceTokenPermissions(issuer: readonly string[], role: readonly string[]): string[] {
  return grantablePermissions(issuer, role).permissions.filter((p) => !SERVICE_TOKEN_REFUSED.includes(p))
}

/** How many of tokens are still in force. */
export function liveTokens(tokens: readonly ApiToken[]): number {
  return tokens.filter((t) => t.status === "active").length
}

const ERROR_KEYS: Readonly<Record<string, string>> = {
  SERVICE_ACCOUNT_SUSPENDED: "errors.suspended",
  SERVICE_ACCOUNT_RETIRED: "errors.retired",
  TOKENS_ACTIVE: "errors.tokensActive",
  USERNAME_TAKEN: "errors.usernameTaken",
  FORBIDDEN: "errors.forbidden",
  NOT_FOUND: "errors.notFound",
}

/** The message key of a refusal the server names, or null for any other. */
export function accountErrorKey(err: unknown): string | null {
  return err instanceof ApiError && err.code ? (ERROR_KEYS[err.code] ?? null) : null
}
