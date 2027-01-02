// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { Fragment } from "react"
import { usePathname, useSearchParams } from "next/navigation"
import { IssuedPlanKeyDialog } from "@/components/plans/issued-key-dialog"
import { useEnvironmentStore } from "@/stores/environment-store"

/**
 * Starts its pages over when the tab switches environment: lists are read
 * again, open dialogs and half-edited forms of the previous one are gone,
 * so nothing shown from one environment is saved into another. A plan key
 * just issued is what outlives the switch: it can be read only that once,
 * so its dialog sits outside what starts over.
 */
export function EnvironmentScope({ children }: { children: React.ReactNode }) {
  const environmentId = useEnvironmentStore((s) => s.activeEnvironmentId)
  // Account tokens are independent of the environment. Even the first
  // automatic choice of a default must keep the one-time dialog mounted.
  const path = usePathname()
  const params = useSearchParams()
  const tokens = path === "/settings/api-tokens" ||
    (path === "/settings" && params?.get("tab") === "api-tokens")
  return (
    <>
      <Fragment key={tokens ? "account:tokens" : environmentId ?? "none"}>{children}</Fragment>
      <IssuedPlanKeyDialog primary />
    </>
  )
}
