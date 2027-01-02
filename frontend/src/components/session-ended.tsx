// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import Link from "next/link"
import { useTranslations } from "next-intl"
import { Button } from "@/components/ui/button"

/**
 * Shown by a page whose sign-in session ended in another tab: nothing of
 * it stays on screen, and nothing is read until a new session starts.
 */
export function SessionEnded() {
  const t = useTranslations("common")
  return (
    <div className="space-y-3 rounded-md border p-6 text-sm">
      <p>{t("sessionEnded")}</p>
      <Button asChild size="sm">
        <Link href="/login">{t("signInAgain")}</Link>
      </Button>
    </div>
  )
}
