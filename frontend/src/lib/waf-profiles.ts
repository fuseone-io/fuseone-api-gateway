// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { WafProfile, WafTarget } from "@/types/waf-profile"

/** Core Rule Set groups a profile may leave out (the gateway refuses the
 * others: they set up, score and report). `stack` ones only apply to some
 * backends: leaving them out when the backend does not use that stack
 * keeps detection and saves time. */
export const CRS_GROUPS: { id: number; key: string; stack?: boolean }[] = [
  { id: 911, key: "methods" },
  { id: 913, key: "scanners" },
  { id: 920, key: "protocol" },
  { id: 921, key: "protocolAttack" },
  { id: 922, key: "multipart" },
  { id: 930, key: "lfi" },
  { id: 931, key: "rfi" },
  { id: 932, key: "rce" },
  { id: 933, key: "php", stack: true },
  { id: 934, key: "generic" },
  { id: 941, key: "xss" },
  { id: 942, key: "sqli" },
  { id: 943, key: "sessionFixation" },
  { id: 944, key: "java", stack: true },
  { id: 950, key: "dataLeakages" },
  { id: 951, key: "sqlLeakages" },
  { id: 952, key: "javaLeakages", stack: true },
  { id: 953, key: "phpLeakages", stack: true },
  { id: 954, key: "iisLeakages", stack: true },
  { id: 955, key: "webShells" },
  { id: 956, key: "rubyLeakages" },
]

/** The most request body a profile inspects, in KiB (64 MiB). */
export const MAX_BODY_LIMIT_KIB = 64 * 1024

export interface WafForm {
  id: string
  name: string
  desc: string
  mode: "detect" | "block"
  paranoiaLevel: string
  exclude: number[]
  /** One per line. */
  removeRules: string
  response: boolean
  /** Empty: the default, 1 MiB. */
  bodyLimitKiB: string
  directives: string
  routes: string[]
  services: string[]
}

export function emptyWafForm(): WafForm {
  return {
    id: "",
    name: "",
    desc: "",
    mode: "detect",
    paranoiaLevel: "1",
    exclude: [],
    removeRules: "",
    response: false,
    bodyLimitKiB: "",
    directives: "",
    routes: [],
    services: [],
  }
}

export function formFromProfile(p: WafProfile): WafForm {
  return {
    id: p.id,
    name: p.name ?? "",
    desc: p.desc ?? "",
    mode: p.mode ?? "detect",
    paranoiaLevel: String(p.paranoia_level ?? 1),
    exclude: p.exclude ?? [],
    removeRules: (p.remove_rules ?? []).join("\n"),
    response: p.response ?? false,
    bodyLimitKiB: p.body_limit ? String(p.body_limit / 1024) : "",
    directives: p.directives ?? "",
    routes: p.routes ?? [],
    services: p.services ?? [],
  }
}

export type WafField = "id" | "removeRules" | "bodyLimit" | "directives"

const lines = (s: string) =>
  s
    .split(/[\n,]/)
    .map((l) => l.trim())
    .filter(Boolean)

/** The profile the form describes, or the first invalid field (as the
 * gateway and the control plane check it). */
export function profileFromForm(
  form: WafForm,
): { ok: true; profile: WafProfile } | { ok: false; field: WafField } {
  if (!/^[A-Za-z0-9_.-]{1,64}$/.test(form.id)) return { ok: false, field: "id" }
  const removeRules = lines(form.removeRules)
  if (removeRules.some((r) => !/^\d+(-\d+)?$/.test(r)) || new Set(removeRules).size !== removeRules.length) {
    return { ok: false, field: "removeRules" }
  }
  let bodyLimit: number | undefined
  if (form.bodyLimitKiB.trim()) {
    // what the gateway takes: a whole number of bytes, 1 to 64 MiB
    const bytes = Math.round(Number(form.bodyLimitKiB.trim()) * 1024)
    if (!Number.isFinite(bytes) || bytes < 1 || bytes > MAX_BODY_LIMIT_KIB * 1024) {
      return { ok: false, field: "bodyLimit" }
    }
    bodyLimit = bytes
  }
  const directives = form.directives.trim()
  if (directives.split("\n").some((l) => /^include/i.test(l.trimStart()))) {
    return { ok: false, field: "directives" }
  }
  const profile: WafProfile = {
    id: form.id,
    ...(form.name.trim() ? { name: form.name.trim() } : {}),
    ...(form.desc.trim() ? { desc: form.desc.trim() } : {}),
    mode: form.mode,
    paranoia_level: Number(form.paranoiaLevel),
    ...(form.exclude.length ? { exclude: [...form.exclude].sort((a, b) => a - b) } : {}),
    ...(removeRules.length ? { remove_rules: removeRules } : {}),
    response: form.response,
    ...(bodyLimit ? { body_limit: bodyLimit } : {}),
    ...(directives ? { directives } : {}),
    routes: form.routes,
    services: form.services,
  }
  return { ok: true, profile }
}

/** The first of `routes` or `services` another profile than `id` names:
 * the gateway would not serve a route two profiles name. */
export function bindingConflict(
  profiles: WafProfile[],
  id: string,
  routes: string[],
  services: string[],
): { kind: "route" | "service"; id: string; profile: string } | null {
  for (const p of profiles) {
    if (p.id === id) continue
    const r = routes.find((x) => p.routes?.includes(x))
    if (r) return { kind: "route", id: r, profile: p.id }
    const s = services.find((x) => p.services?.includes(x))
    if (s) return { kind: "service", id: s, profile: p.id }
  }
  return null
}

/** The targets a picker offers: the catalog, then the ids the profile names
 * that are no longer in it (deleted), so that they can be taken out. */
export function pickerTargets(catalog: WafTarget[], chosen: string[]): WafTarget[] {
  const known = new Set(catalog.map((t) => t.id))
  const gone = chosen
    .filter((id) => !known.has(id))
    .map((id) => ({ id, label: id, detail: "", missing: true }))
  return gone.length ? [...catalog, ...gone] : catalog
}

/** Who names each route (or service), other than the profile `editing`. */
export function targetOwners(
  profiles: WafProfile[],
  kind: "routes" | "services",
  editing: string,
): Map<string, string> {
  const owners = new Map<string, string>()
  for (const p of profiles) {
    if (p.id === editing) continue
    for (const id of p[kind] ?? []) if (!owners.has(id)) owners.set(id, p.id)
  }
  return owners
}
