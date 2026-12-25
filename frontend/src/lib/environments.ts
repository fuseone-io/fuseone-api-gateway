// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { Environment, EnvironmentEngine } from "@/types/environment"

/** The gateways an environment's configuration can be written to, with the
 * message keys (settings.environments) that name and explain them. */
export const ENGINES: { value: EnvironmentEngine; label: string; hint: string }[] = [
  { value: "fuseone-gw", label: "engineFuseone", hint: "engineFuseoneHint" },
  { value: "apisix", label: "engineAdminApi", hint: "engineAdminApiHint" },
]

/** An environment's engine; environments saved before engines existed are
 * on the Admin API. */
export function engineOf(env: Partial<Pick<Environment, "engine">>): EnvironmentEngine {
  return env.engine ?? "apisix"
}

/** On the FuseOne Gateway, global policies are platform flows: an
 * unconditional pre flow runs where a global rule did. */
export function globalPoliciesAreFlows(env: Partial<Pick<Environment, "engine">> | undefined): boolean {
  return !!env && engineOf(env) === "fuseone-gw"
}

/** Whether the engine writes through an Admin API (and so needs its URLs). */
export function usesAdminApi(engine: EnvironmentEngine): boolean {
  return engine === "apisix"
}

export function canSaveEnvironment(form: { name: string; engine: EnvironmentEngine; adminUrl: string }): boolean {
  return form.name.trim() !== "" && (!usesAdminApi(form.engine) || form.adminUrl.trim() !== "")
}
