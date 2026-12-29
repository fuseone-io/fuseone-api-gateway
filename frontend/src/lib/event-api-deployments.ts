// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { Environment } from "@/types/environment"
import type { EventApiDeployment } from "@/types/event-api"

const byOrder = (a: Environment, b: Environment) => a.sort_order - b.sort_order || a.name.localeCompare(b.name)

/** The environment the console works on: the active one, or the default. */
export function currentEnvironment(environments: Environment[], activeId: string | null): Environment | undefined {
  return environments.find((e) => e.id === activeId) ?? environments.find((e) => e.is_default)
}

/** The Event API's deployment in an environment, if it has one. */
export function deploymentIn(
  deployments: EventApiDeployment[] | undefined,
  environmentId: string | undefined,
): EventApiDeployment | undefined {
  return deployments?.find((d) => d.environment_id === environmentId)
}

/** The environments the Event API is deployed in, in the environments' order. */
export function deployedEnvironments(
  deployments: EventApiDeployment[] | undefined,
  environments: Environment[],
): { env: Environment; deployment: EventApiDeployment }[] {
  return [...environments]
    .sort(byOrder)
    .flatMap((env) => {
      const deployment = deploymentIn(deployments, env.id)
      return deployment ? [{ env, deployment }] : []
    })
}

/** The environments a promotion from sourceId can go to. */
export function promotionTargets(environments: Environment[], sourceId: string | undefined): Environment[] {
  return environments.filter((e) => e.id !== sourceId).sort(byOrder)
}
