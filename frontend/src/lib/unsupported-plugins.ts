// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Plugins the console once offered that the API Gateway does not run. A route
// that holds one answers 503, so the backend refuses to deploy an API whose
// flows enable one. Their forms stay, so an existing policy can still be read
// and removed.

export const UNSUPPORTED_PLUGINS: string[] = [
  "authz-casbin", "authz-casdoor", "aws-lambda", "azure-functions", "body-transformer",
  "cas-auth", "datadog", "degraphql", "google-cloud-logging", "loggly", "openwhisk",
  "serverless-post-function", "serverless-pre-function", "skywalking", "splunk-hec-logging",
  "tencent-cloud-cls", "wolf-rbac", "workflow",
]

const unsupported = new Set(UNSUPPORTED_PLUGINS)

export function isUnsupportedPlugin(name: string): boolean {
  return unsupported.has(name)
}

// The gateway accepts these names for compatibility but builds no plugin.
// Keep existing policies readable and deployable.
const ignored = new Set(["prometheus", "zipkin"])

export function canOfferPlugin(name: string): boolean {
  return !isUnsupportedPlugin(name) && !ignored.has(name)
}

type Policy = { name: string; enabled: boolean; config?: Record<string, unknown> }

function activeNames(policies: Policy[], matches: (name: string) => boolean): string {
  const names = new Set<string>()
  for (const policy of policies) {
    const meta = policy.config?._meta as { disable?: unknown } | undefined
    if (policy.enabled && meta?.disable !== true && matches(policy.name)) names.add(policy.name)
  }
  return [...names].join(", ")
}

export function unsupportedPolicyWarning(policies: Policy[], locale = "pt-BR"): string | null {
  const names = activeNames(policies, isUnsupportedPlugin)
  if (!names) return null
  return locale === "pt-BR"
    ? `O gateway recusará o deploy. Remova ou desative as políticas sem suporte (${names}).`
    : `The gateway will reject this deployment. Remove or disable the unsupported policies (${names}).`
}

export function ignoredPolicyWarning(policies: Policy[], locale: string): string | null {
  const names = activeNames(policies, (name) => ignored.has(name))
  if (!names) return null
  return locale === "pt-BR"
    ? `O gateway aceita estas configurações por compatibilidade e as ignora (${names}).`
    : `The gateway accepts these settings for compatibility and ignores them (${names}).`
}
