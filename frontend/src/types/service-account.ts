// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

/** An identity for automation that belongs to no person. */
export interface ServiceAccount {
  id: string
  username: string
  display_name: string
  description: string
  role_id: string
  role_name: string
  /** What its role grants now. */
  role_permissions: string[]
  status: "active" | "suspended" | "retired"
  /** The person who created it; absent once that person is deleted. */
  created_by?: string
  created_by_username?: string
  retired_at?: string
  created_at: string
  updated_at: string
}

/** A role the caller may give a service account now. */
export interface AssignableRole {
  id: string
  name: string
  description: string
  permissions: string[]
}

export interface CreateServiceAccountRequest {
  username: string
  display_name: string
  description: string
  role_id: string
}

/** Only the fields sent change; status suspends or reactivates. */
export interface UpdateServiceAccountRequest {
  display_name?: string
  description?: string
  role_id?: string
  status?: "active" | "suspended"
}

/** A token for a service account: its owner is the account in the path. */
export interface CreateServiceAccountTokenRequest {
  name: string
  description?: string
  permissions: string[]
  expires_at: string
}
