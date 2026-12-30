// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

export const locales = ["en", "pt-BR"] as const
export type Locale = (typeof locales)[number]
export const defaultLocale: Locale = "en"

// Each language is named in itself, so anyone can find their own.
export const localeLabels: Record<Locale, string> = {
  en: "English",
  "pt-BR": "Português (Brasil)",
}

// The console keeps the same cookie, so one choice serves both.
export const LOCALE_COOKIE = "fuseone_locale"
export const LOCALE_COOKIE_MAX_AGE = 60 * 60 * 24 * 365

export function resolveLocale(value: string | null | undefined): Locale {
  return (locales as readonly string[]).includes(value ?? "") ? (value as Locale) : defaultLocale
}
