"use client"

import { Fragment } from "react"
import { useEnvironmentStore } from "@/stores/environment-store"

/**
 * Starts its pages over when the tab switches environment: lists are read
 * again, open dialogs and half-edited forms of the previous one are gone,
 * so nothing shown from one environment is saved into another.
 */
export function EnvironmentScope({ children }: { children: React.ReactNode }) {
  const environmentId = useEnvironmentStore((s) => s.activeEnvironmentId)
  return <Fragment key={environmentId ?? "none"}>{children}</Fragment>
}
