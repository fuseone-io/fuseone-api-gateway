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

/** The warning for the enabled policies of a flow the gateway does not run, or null. */
export function unsupportedPolicyWarning(policies: { name: string; enabled: boolean }[]): string | null {
  const names = [...new Set(policies.filter((p) => p.enabled && isUnsupportedPlugin(p.name)).map((p) => p.name))]
  if (names.length === 0) return null
  const list = names.join(", ")
  return names.length === 1
    ? `O API Gateway não executa a policy ${list}: o deploy deste flow é recusado. Remova ou desative a policy.`
    : `O API Gateway não executa as policies ${list}: o deploy deste flow é recusado. Remova ou desative essas policies.`
}
