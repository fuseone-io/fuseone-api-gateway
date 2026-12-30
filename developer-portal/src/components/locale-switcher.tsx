// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { Languages } from "lucide-react"
import { useLocale, useTranslations } from "next-intl"
import { Button } from "@/components/ui/button"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { cn } from "@/lib/utils"
import { localeLabels, locales, resolveLocale } from "@/i18n/config"
import { useLocaleStore } from "@/stores/locale-store"

export function LocaleSwitcher({ className }: { className?: string }) {
  const t = useTranslations("locale")
  const locale = useLocale()
  const setLocale = useLocaleStore((s) => s.setLocale)

  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button variant="ghost" size="sm" aria-label={t("label")} className={cn("gap-1.5", className)}>
          <Languages className="h-4 w-4" />
          <span className="text-xs font-medium uppercase">{locale === "pt-BR" ? "PT" : "EN"}</span>
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        <DropdownMenuRadioGroup value={locale} onValueChange={(value) => setLocale(resolveLocale(value))}>
          {locales.map((l) => (
            <DropdownMenuRadioItem key={l} value={l} lang={l}>
              {localeLabels[l]}
            </DropdownMenuRadioItem>
          ))}
        </DropdownMenuRadioGroup>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}
