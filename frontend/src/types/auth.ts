// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

export interface User {
  id: string
  username: string
  email?: string
  display_name: string
  role_id: string
  role_name: string
  is_active: boolean
  avatar_url?: string
  totp_enabled: boolean
  last_login_at?: string
  created_at: string
  updated_at: string
  /** From /auth/me: the permissions the session acts with. */
  permissions?: string[]
  /** From /auth/me: what this session and the current issuer role both grant. */
  api_token_grants?: string[]
  /** A person, or a service account acting with one of its tokens. */
  kind?: "person" | "service"
}

export interface TokenResponse {
  access_token: string
  refresh_token: string
  expires_at: string
  user: User
}

export interface Role {
  id: string
  name: string
  description: string
  permissions: string[]
  is_system: boolean
  created_at: string
  updated_at: string
}

export interface CreateUserRequest {
  username: string
  email?: string
  display_name: string
  password: string
  role_id: string
  is_active: boolean
}

/** A field left out is kept as it is; an empty email clears it. */
export interface UpdateUserRequest {
  username?: string
  email?: string
  display_name?: string
  role_id?: string
  is_active?: boolean
}

export interface ResetPasswordRequest {
  new_password: string
}

export interface CreateRoleRequest {
  name: string
  description: string
  permissions: string[]
}

export interface UpdateRoleRequest {
  name: string
  description: string
  permissions: string[]
}

export interface UpdateProfileRequest {
  display_name: string
  email?: string
  avatar_url?: string
}

export interface ChangePasswordRequest {
  current_password: string
  new_password: string
}

export interface TOTPSetupResponse {
  secret: string
  url: string
}

export interface AuditLog {
  id: string
  user_id: string
  user_name: string
  action: string
  resource_type: string
  resource_id?: string
  details: string
  ip_address: string
  user_agent: string
  status: string
  error_message?: string
  /** The API token the action was taken with, if any. */
  api_token_id?: string
  api_token_name?: string
  /** Who acted: a person, or a service account with one of its tokens. */
  actor_kind?: "person" | "service"
  created_at: string
}
