// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Stub: replaced by the implementation.
export const API_TOKEN_NAME_MAX = 100
export const API_TOKEN_DESCRIPTION_MAX = 500
export const API_TOKEN_EXPIRY_DAYS: readonly number[] = []
export const API_TOKEN_DEFAULT_EXPIRY_DAYS = 0

export function holds(_perms: readonly string[], _permission: string): boolean {
  return false
}

export interface Grantable {
  wildcard: boolean
  permissions: string[]
}

export function grantablePermissions(_issuer: readonly string[], _owner: readonly string[]): Grantable {
  return { wildcard: false, permissions: [] }
}

export function permissionsByResource(_perms: readonly string[]): [string, string[]][] {
  return []
}

export function expiresAt(_days: number, now: Date = new Date()): string {
  return now.toISOString()
}
