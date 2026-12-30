// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

/** An API token as listed: never its secret. */
export interface ApiToken {
  id: string
  name: string
  description: string
  owner_id: string
  owner_username: string
  created_by?: string
  /** The start of the token, to tell tokens apart. */
  prefix: string
  permissions: string[]
  expires_at: string
  last_used_at?: string
  last_used_ip?: string
  revoked_at?: string
  revoked_by?: string
  created_at: string
  /** active: not expired and not revoked, as of the answer. */
  status: "active" | "expired" | "revoked"
}

export interface CreateApiTokenRequest {
  name: string
  description?: string
  permissions: string[]
  expires_at: string
  /** Another user's id; needs users:write. Left out for the caller's own. */
  owner_id?: string
}

/** The answer to a creation: the only time the token itself is shown. */
export interface CreatedApiToken extends ApiToken {
  token: string
}
