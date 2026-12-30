// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { useTranslations } from "next-intl"

const statuses = ["active", "pending", "suspended", "revoked"] as const
const lifecycles = ["draft", "active", "deprecated", "retired"] as const

function known<T extends string>(values: readonly T[], value: string): value is T {
  return (values as readonly string[]).includes(value)
}

// A status or lifecycle the portal does not know yet is shown as the backend
// sent it, never as a message key.
export function useStatusLabel() {
  const t = useTranslations("status")
  return (status: string) => (known(statuses, status) ? t(status) : status)
}

export function useLifecycleLabel() {
  const t = useTranslations("lifecycle")
  return (lifecycle: string) => (known(lifecycles, lifecycle) ? t(lifecycle) : lifecycle)
}
