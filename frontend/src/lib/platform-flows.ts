// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { PlatformFlow } from "@/types/platform-flow"

export const FLOW_METHODS = ["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"]

/** The enabled flows in the order the gateway runs them: `pre` flows, then
 * `post` flows (the route's own policies run in between), each by
 * descending priority, then id. */
/** The priority of the flows global policies became (and above it, the
 * platform's own): they run before every flow made here. */
export const GLOBAL_POLICY_PRIORITY = 9007199254740990

/** The platform's own flow: managed by the platform, never edited here. */
export function isSystemFlow(f: PlatformFlow): boolean {
  return f.system === true
}

export function executionOrder(flows: PlatformFlow[]): PlatformFlow[] {
  const byPriority = (a: PlatformFlow, b: PlatformFlow) =>
    (b.priority ?? 0) - (a.priority ?? 0) || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0)
  const enabled = flows.filter((f) => (f.status ?? 1) === 1)
  return [
    ...enabled.filter((f) => f.stage !== "post").sort(byPriority),
    ...enabled.filter((f) => f.stage === "post").sort(byPriority),
  ]
}

export interface FlowForm {
  id: string
  name: string
  stage: "pre" | "post"
  priority: string
  enabled: boolean
  /** One per line. */
  uris: string
  hosts: string
  methods: string[]
  /** JSON. */
  vars: string
  plugins: string
}

export function emptyFlowForm(): FlowForm {
  return {
    id: "",
    name: "",
    stage: "pre",
    priority: "0",
    enabled: true,
    uris: "",
    hosts: "",
    methods: [],
    vars: "",
    plugins: "{}",
  }
}

export function formFromFlow(f: PlatformFlow): FlowForm {
  return {
    id: f.id,
    name: f.name ?? "",
    stage: f.stage ?? "pre",
    priority: String(f.priority ?? 0),
    enabled: (f.status ?? 1) === 1,
    uris: (f.uris ?? []).join("\n"),
    hosts: (f.hosts ?? []).join("\n"),
    methods: f.methods ?? [],
    vars: f.vars ? JSON.stringify(f.vars) : "",
    plugins: JSON.stringify(f.plugins ?? {}, null, 2),
  }
}

export type FlowField = "id" | "priority" | "uris" | "hosts" | "vars" | "plugins"

const lines = (s: string) =>
  s
    .split(/[\n,]/)
    .map((l) => l.trim())
    .filter(Boolean)

function json(s: string): { ok: true; value: unknown } | { ok: false } {
  try {
    return { ok: true, value: JSON.parse(s) }
  } catch {
    return { ok: false }
  }
}

/** The flow the form describes, or the first invalid field. */
export function flowFromForm(
  form: FlowForm,
): { ok: true; flow: PlatformFlow } | { ok: false; field: FlowField } {
  if (!/^[A-Za-z0-9_.-]{1,64}$/.test(form.id)) return { ok: false, field: "id" }
  if (!/^-?\d+$/.test(form.priority.trim())) return { ok: false, field: "priority" }
  const uris = lines(form.uris)
  if (uris.some((u) => !u.startsWith("/"))) return { ok: false, field: "uris" }
  const hosts = lines(form.hosts)
  const plugins = json(form.plugins.trim() || "{}")
  if (
    !plugins.ok ||
    typeof plugins.value !== "object" ||
    plugins.value === null ||
    Array.isArray(plugins.value)
  ) {
    return { ok: false, field: "plugins" }
  }
  let vars: unknown[] | undefined
  if (form.vars.trim()) {
    const v = json(form.vars)
    if (!v.ok || !Array.isArray(v.value)) return { ok: false, field: "vars" }
    vars = v.value
  }
  const flow: PlatformFlow = {
    id: form.id,
    ...(form.name.trim() ? { name: form.name.trim() } : {}),
    stage: form.stage,
    priority: Number(form.priority.trim()),
    status: form.enabled ? 1 : 0,
    ...(uris.length ? { uris } : {}),
    ...(hosts.length ? { hosts } : {}),
    ...(form.methods.length ? { methods: form.methods } : {}),
    ...(vars ? { vars } : {}),
    plugins: plugins.value as Record<string, unknown>,
  }
  return { ok: true, flow }
}
