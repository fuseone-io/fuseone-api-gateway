// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// Filters of the audit log; each label is a key in the audit messages.
export const AUDIT_ACTION_OPTIONS: readonly { value: string; labelKey: string }[] = [
  { value: "all", labelKey: "allActions" },
  { value: "create", labelKey: "actionCreate" },
  { value: "update", labelKey: "actionUpdate" },
  { value: "delete", labelKey: "actionDelete" },
  { value: "revoke", labelKey: "actionRevoke" },
  { value: "suspend", labelKey: "actionSuspend" },
  { value: "reactivate", labelKey: "actionReactivate" },
  { value: "retire", labelKey: "actionRetire" },
  { value: "login", labelKey: "actionLogin" },
  { value: "logout", labelKey: "actionLogout" },
]

export const AUDIT_RESOURCE_OPTIONS: readonly { value: string; labelKey: string }[] = [
  { value: "all", labelKey: "allResources" },
  { value: "route", labelKey: "resourceRoute" },
  { value: "service", labelKey: "resourceService" },
  { value: "upstream", labelKey: "resourceUpstream" },
  { value: "consumer", labelKey: "resourceConsumer" },
  { value: "ssl", labelKey: "resourceSsl" },
  { value: "global_rule", labelKey: "resourceGlobalRule" },
  { value: "plugin_config", labelKey: "resourcePluginConfig" },
  { value: "stream_route", labelKey: "resourceStreamRoute" },
  { value: "user", labelKey: "resourceUser" },
  { value: "role", labelKey: "resourceRole" },
  { value: "api_token", labelKey: "resourceApiToken" },
  { value: "service_account", labelKey: "resourceServiceAccount" },
]
