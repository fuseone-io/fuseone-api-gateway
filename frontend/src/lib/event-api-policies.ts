// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

/** An Event API's policies: plugin name → configuration, on each of its routes. */
export type Policies = Record<string, Record<string, unknown>>

/**
 * Plugins the Event API editor does not offer. The routes set their own
 * proxy-rewrite (the backend refuses it), and the others send the requests
 * elsewhere than the Event Gateway.
 */
export const EVENT_API_EXCLUDED_PLUGINS = ["proxy-rewrite", "redirect", "traffic-split", "grpc-transcode"] as const

const isObject = (v: unknown): v is Record<string, unknown> => typeof v === "object" && v !== null && !Array.isArray(v)

/** The stored plugins as policies, leaving out configurations that are not objects. */
export function toPolicies(plugins: Record<string, unknown> | null | undefined): Policies {
  const out: Policies = {}
  for (const [name, config] of Object.entries(plugins ?? {})) {
    if (isObject(config)) out[name] = config
  }
  return out
}

export function withPolicy(policies: Policies, name: string, config: Record<string, unknown>): Policies {
  return { ...policies, [name]: config }
}

export function withoutPolicy(policies: Policies, name: string): Policies {
  const next = { ...policies }
  delete next[name]
  return next
}

/** A configuration typed as JSON: an object, or nothing for {}. */
export function parsePolicyConfig(text: string): { config: Record<string, unknown> } | { error: "invalidJson" | "notObject" } {
  if (!text.trim()) return { config: {} }
  let value: unknown
  try {
    value = JSON.parse(text)
  } catch {
    return { error: "invalidJson" }
  }
  return isObject(value) ? { config: value } : { error: "notObject" }
}

function canonical(v: unknown): unknown {
  if (Array.isArray(v)) return v.map(canonical)
  if (isObject(v)) {
    return Object.fromEntries(
      Object.keys(v)
        .sort()
        .map((k) => [k, canonical(v[k])]),
    )
  }
  return v
}

/** Whether two sets of policies hold the same values, whatever the order of their keys. */
export function samePolicies(a: Policies, b: Policies): boolean {
  return JSON.stringify(canonical(a)) === JSON.stringify(canonical(b))
}
