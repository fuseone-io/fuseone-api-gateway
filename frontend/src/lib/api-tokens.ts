// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { PERMISSION_GROUPS, expandPermissions } from "@/lib/permissions"

// The server's limits (backend/internal/handler/api_token.go).
export const API_TOKEN_NAME_MAX = 100
export const API_TOKEN_DESCRIPTION_MAX = 500

/**
 * Lifetimes offered, in days. The server takes at most 366 days by its own
 * clock: a year leaves a day for a clock that is off.
 */
export const API_TOKEN_EXPIRY_DAYS: readonly number[] = [7, 30, 90, 180, 365]
export const API_TOKEN_DEFAULT_EXPIRY_DAYS = 90

// As the server writes a permission: * or resource:action.
const PERMISSION = /^(\*|[a-z][a-z0-9_]*:[a-z]+)$/

const CATALOG = expandPermissions(PERMISSION_GROUPS.flatMap((g) => [...g.permissions]))

/** Whether perms holds permission, listed or under the wildcard. */
export function holds(perms: readonly string[], permission: string): boolean {
  return perms.includes("*") || perms.includes(permission)
}

export interface Grantable {
  /** Whether * can be granted: only when both hold it. */
  wildcard: boolean
  /** The permissions both hold, one by one, sorted. */
  permissions: string[]
}

/**
 * What a token can be given: what the issuer's session and the owner's
 * role both hold. The server checks the same against the roles as they are
 * when the token is stored, and refuses anything else.
 */
export function grantablePermissions(issuer: readonly string[], owner: readonly string[]): Grantable {
  const candidates = new Set<string>()
  for (const p of [...issuer, ...owner]) if (p !== "*") candidates.add(p)
  if (issuer.includes("*") || owner.includes("*")) for (const p of CATALOG) candidates.add(p)
  return {
    wildcard: issuer.includes("*") && owner.includes("*"),
    permissions: [...candidates]
      .filter((p) => PERMISSION.test(p) && holds(issuer, p) && holds(owner, p))
      .sort(),
  }
}

/** Permissions grouped by their resource, both in order. */
export function permissionsByResource(perms: readonly string[]): [string, string[]][] {
  const groups = new Map<string, string[]>()
  for (const p of [...perms].sort()) {
    const resource = p.split(":")[0]
    groups.set(resource, [...(groups.get(resource) ?? []), p])
  }
  return [...groups.entries()]
}

/** The expiry days from now, as the server reads it. */
export function expiresAt(days: number, now: Date = new Date()): string {
  return new Date(now.getTime() + days * 24 * 60 * 60 * 1000).toISOString()
}
