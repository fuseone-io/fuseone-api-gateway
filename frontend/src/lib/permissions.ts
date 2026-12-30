// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

/**
 * Permission groups for the Roles UI.
 *
 * Some FuseOne features map to multiple backend permission strings
 * (e.g. "APIs" bundles apis + routes + services + upstreams).
 * The `permissions` array holds the user-facing toggle keys (read / write),
 * and `bundled` lists extra backend permissions that are silently
 * included when the corresponding action is selected. A permission a role
 * holds that no group offers is kept as it is.
 */

export type PermissionGroup = {
  group: string
  permissions: readonly string[]
  /** Extra backend permissions auto-included per action (read/write). */
  bundled?: Readonly<Record<string, readonly string[]>>
  /** Permissions an action is of no use without, selected with it. */
  requires?: Readonly<Record<string, readonly string[]>>
  /** Key, in settings.roles, of a note shown under the group. */
  note?: string
}

export const PERMISSION_GROUPS: PermissionGroup[] = [
  {
    group: "APIs",
    permissions: ["apis:read", "apis:write"],
    bundled: {
      "apis:read": ["routes:read", "services:read", "upstreams:read"],
      "apis:write": ["routes:write", "services:write", "upstreams:write"],
    },
  },
  { group: "Applications & Plans", permissions: ["consumers:read", "consumers:write"] },
  {
    // The portal's own pages need portal:read; subscribing and issuing a
    // key need portal:subscribe as well (handler/portal_routes.go).
    group: "Developer Portal",
    permissions: ["portal:read", "portal:subscribe"],
    requires: { "portal:subscribe": ["portal:read"] },
    note: "portalSubscribeNeedsRead",
  },
  { group: "Policies", permissions: ["plugins:read", "plugins:write"] },
  { group: "Global Policies", permissions: ["global_rules:read", "global_rules:write"] },
  { group: "SSL Certificates", permissions: ["ssl:read", "ssl:write"] },
  { group: "Stream Proxy", permissions: ["stream_routes:read", "stream_routes:write"] },
  { group: "gRPC Protos", permissions: ["protos:read", "protos:write"] },
  { group: "Secrets", permissions: ["secrets:read", "secrets:write"] },
  { group: "Event Gateway", permissions: ["kafka:read", "kafka:write"] },
  { group: "AI Gateway", permissions: ["ai_metrics:read"] },
  { group: "Dashboard", permissions: ["dashboard:read"] },
  { group: "Monitoring & Reports", permissions: ["monitoring:read", "monitoring:write"] },
  { group: "Access Logs", permissions: ["logs:read"] },
  { group: "Testing", permissions: ["testing:read", "testing:write"] },
  { group: "Audit Log", permissions: ["audit:read"] },
  { group: "Environments", permissions: ["environments:write"] },
  { group: "Users & Roles", permissions: ["users:read", "users:write"] },
  { group: "Settings", permissions: ["settings:read", "settings:write"] },
] as const

const OFFERED = new Set(PERMISSION_GROUPS.flatMap((g) => g.permissions))

const REQUIRES: ReadonlyMap<string, readonly string[]> = new Map(
  PERMISSION_GROUPS.flatMap((g) => Object.entries(g.requires ?? {})),
)

/** Select perm, and what it requires. */
export function selectPermission(perms: readonly string[], perm: string): string[] {
  const next = new Set(perms)
  const add = (p: string) => {
    if (next.has(p)) return
    next.add(p)
    for (const r of REQUIRES.get(p) ?? []) add(r)
  }
  add(perm)
  return Array.from(next)
}

/** Clear perm, and what requires it. */
export function clearPermission(perms: readonly string[], perm: string): string[] {
  const gone = new Set([perm])
  let grew = true
  while (grew) {
    grew = false
    for (const [p, needs] of REQUIRES) {
      if (!gone.has(p) && needs.some((n) => gone.has(n))) {
        gone.add(p)
        grew = true
      }
    }
  }
  return perms.filter((p) => !gone.has(p))
}

/** The permissions of perms no group offers: kept, never shown as toggles. */
export function otherPermissions(perms: readonly string[]): string[] {
  return perms.filter((p) => !OFFERED.has(p))
}

/** Every permission the groups offer, and the others perms holds. */
export function selectAllPermissions(perms: readonly string[]): string[] {
  return [...OFFERED, ...otherPermissions(perms)]
}

/** No permission the groups offer; the others perms holds are kept. */
export function clearAllPermissions(perms: readonly string[]): string[] {
  return otherPermissions(perms)
}

/** Expand a set of UI permissions into the full set including bundled ones. */
export function expandPermissions(perms: string[]): string[] {
  const expanded = new Set(perms)
  for (const group of PERMISSION_GROUPS) {
    if (!group.bundled) continue
    for (const [trigger, extras] of Object.entries(group.bundled)) {
      if (expanded.has(trigger)) {
        for (const e of extras) expanded.add(e)
      }
    }
  }
  return Array.from(expanded)
}

/**
 * Collapse backend permissions back to UI permissions: hide the ones bundled
 * with an action the role holds. One bundled with an action it does not
 * hold is the role's own, and is kept.
 */
export function collapsePermissions(perms: string[]): string[] {
  const held = new Set(perms)
  const hidden = new Set<string>()
  for (const group of PERMISSION_GROUPS) {
    if (!group.bundled) continue
    for (const [trigger, extras] of Object.entries(group.bundled)) {
      if (!held.has(trigger)) continue
      for (const e of extras) hidden.add(e)
    }
  }
  return perms.filter((p) => !hidden.has(p))
}
