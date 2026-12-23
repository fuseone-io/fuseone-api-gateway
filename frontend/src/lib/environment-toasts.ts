// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { EnvironmentChangedError } from "@/lib/active-environment"

const CHANGED = new EnvironmentChangedError().message

/**
 * Pages show a failed request with `toast.error(err.message)`. A request
 * cancelled by an environment switch is not a failure the user needs to see:
 * the page that made it is already gone.
 */
export function quietEnvironmentChanges<T extends { error: (message: never, ...rest: never[]) => unknown }>(toast: T) {
  const show = toast.error
  toast.error = ((message: unknown, ...rest: unknown[]) => {
    if (message === CHANGED) return undefined
    return (show as (...args: unknown[]) => unknown).call(toast, message, ...rest)
  }) as T["error"]
}
