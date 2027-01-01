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
  /** Optional translation keys in settings.roles. */
  label?: string
  actionLabels?: Readonly<Record<string, string>>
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
  // Consumers and consumer groups: the model before plans.
  { group: "Consumers", label: "consumersLegacy", permissions: ["consumers:read", "consumers:write"] },
  // An API's plans, the applications that subscribe to them, the
  // subscriptions and their keys (handler/plan.go, plan_subscription.go).
  {
    group: "Plans",
    label: "plans",
    permissions: ["plans:read", "plans:write"],
    requires: { "plans:write": ["plans:read"] },
  },
  {
    group: "Applications",
    label: "planApplications",
    permissions: ["applications:read", "applications:write"],
    requires: { "applications:write": ["applications:read"] },
  },
  {
    group: "Plan subscriptions",
    label: "planSubscriptions",
    permissions: ["plan_subscriptions:read", "plan_subscriptions:write"],
    requires: { "plan_subscriptions:write": ["plan_subscriptions:read"] },
  },
  {
    group: "Plan keys",
    label: "planKeys",
    permissions: ["plan_keys:write"],
    requires: { "plan_keys:write": ["plan_subscriptions:read"] },
  },
  {
    // Admin-only by default: automatic approval and keyless plans admit
    // calls without anyone deciding each subscription.
    group: "Open access",
    label: "planOpenAccess",
    permissions: ["plan_open_access:write"],
    requires: { "plan_open_access:write": ["plans:write"] },
    note: "planOpenAccessNote",
  },
  {
    // Admin-only by default: an environment's first adhesion, and its
    // offline window (handler/plan_adhesion.go).
    group: "Plans activation",
    label: "planActivation",
    permissions: ["plan_activation:write"],
    requires: { "plan_activation:write": ["apis:write"] },
    note: "planActivationNote",
  },
  {
    // The portal's own pages need portal:read; subscribing and issuing a
    // key need portal:subscribe as well (handler/portal_routes.go).
    group: "Developer Portal",
    label: "developerPortal",
    actionLabels: { "portal:read": "portalRead", "portal:subscribe": "portalSubscribe" },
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
  {
    // Independent of each other and of users: managing service accounts
    // also needs a person's session (handler/service_account.go).
    group: "Service Accounts",
    label: "serviceAccounts",
    permissions: ["service_accounts:read", "service_accounts:write"],
    note: "serviceAccountsNote",
  },
  { group: "Settings", permissions: ["settings:read", "settings:write"] },
] as const

const OFFERED = new Set(PERMISSION_GROUPS.flatMap((g) => g.permissions))

const REQUIRES: ReadonlyMap<string, readonly string[]> = new Map(
  PERMISSION_GROUPS.flatMap((g) => Object.entries(g.requires ?? {})),
)

// Expand only actions the administrator selects. A saved role can have
// apis:write without some or all of the other write permissions.
export function selectPermission(perms: readonly string[], perm: string): string[] {
  const next = new Set(perms)
  const add = (p: string) => {
    if (next.has(p)) return
    for (const grant of expandPermissions([p])) next.add(grant)
    for (const r of REQUIRES.get(p) ?? []) add(r)
  }
  add(perm)
  return Array.from(next)
}

/** Clear perm, and what requires it. */
export function clearPermission(perms: readonly string[], perm: string): string[] {
  const gone = new Set(expandPermissions([perm]))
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

/** The permissions outside the catalog. */
export function otherPermissions(perms: readonly string[]): string[] {
  return perms.filter((p) => !OFFERED.has(p))
}

/** Every permission the groups offer, and the others perms holds. */
export function selectAllPermissions(perms: readonly string[]): string[] {
  return expandPermissions([...OFFERED, ...otherPermissions(perms)])
}

/** No permission the groups offer; the others perms holds are kept. */
export function clearAllPermissions(perms: readonly string[]): string[] {
  return otherPermissions(collapsePermissions(perms))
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
export function collapsePermissions(perms: readonly string[]): string[] {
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
