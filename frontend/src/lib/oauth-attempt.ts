// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// The OAuth sign-in this tab started. It survives the trip to the provider
// in sessionStorage and is read once, by the callback page.

export interface OAuthAttempt {
  provider: string
  state: string
  binding: string
}

const KEYS = { provider: "oauth_provider", state: "oauth_state", binding: "oauth_binding" } as const

export function saveOAuthAttempt(attempt: OAuthAttempt) {
  for (const [field, key] of Object.entries(KEYS)) {
    sessionStorage.setItem(key, attempt[field as keyof OAuthAttempt])
  }
}

// takeOAuthAttempt returns the started attempt and forgets it, or null if
// none was started here or part of it is missing.
export function takeOAuthAttempt(): OAuthAttempt | null {
  const attempt = {
    provider: sessionStorage.getItem(KEYS.provider) ?? "",
    state: sessionStorage.getItem(KEYS.state) ?? "",
    binding: sessionStorage.getItem(KEYS.binding) ?? "",
  }
  for (const key of Object.values(KEYS)) sessionStorage.removeItem(key)
  return attempt.provider && attempt.state && attempt.binding ? attempt : null
}
