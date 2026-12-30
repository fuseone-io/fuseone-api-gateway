// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useEffect, useState } from "react"
import { NextIntlClientProvider } from "next-intl"
import type { Locale } from "@/i18n/config"
import { messages } from "@/i18n/messages"
import { useLocaleStore } from "@/stores/locale-store"

export function I18nProvider({
  initialLocale,
  children,
}: {
  initialLocale: Locale
  children: React.ReactNode
}) {
  const chosen = useLocaleStore((s) => s.locale)
  const locale = chosen ?? initialLocale

  // Dates appear only after the browser loads them, so they can follow the
  // browser's time zone; the server renders none.
  const [timeZone, setTimeZone] = useState("UTC")
  useEffect(() => {
    setTimeZone(Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC")
  }, [])

  useEffect(() => {
    document.documentElement.lang = locale
  }, [locale])

  return (
    <NextIntlClientProvider locale={locale} messages={messages[locale]} timeZone={timeZone}>
      {/* React places these in the head on both server and client. Prefetched
          routes must not restore metadata from the previous language. */}
      <title>{messages[locale].metadata.title}</title>
      <meta name="description" content={messages[locale].metadata.description} />
      {children}
    </NextIntlClientProvider>
  )
}
