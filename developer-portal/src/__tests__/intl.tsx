// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// render() wraps the page in the portal's own I18nProvider, so the tests read
// the texts the messages hold, in the language they ask for.

import type { ReactElement, ReactNode } from "react"
import { render as rtlRender, type RenderOptions } from "@testing-library/react"
import { I18nProvider } from "@/components/i18n-provider"
import type { Locale } from "@/i18n/config"
import { useLocaleStore } from "@/stores/locale-store"

export * from "@testing-library/react"

export function render(
  ui: ReactElement,
  { locale = "en", ...options }: Omit<RenderOptions, "wrapper"> & { locale?: Locale } = {},
) {
  useLocaleStore.setState({ locale: null })
  const wrapper = ({ children }: { children: ReactNode }) => (
    <I18nProvider initialLocale={locale}>{children}</I18nProvider>
  )
  return rtlRender(ui, { wrapper, ...options })
}
