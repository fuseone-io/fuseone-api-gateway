// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { act, cleanup, fireEvent, render, screen } from "./intl"
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest"
import { useTranslations } from "next-intl"
import { LOCALE_COOKIE, resolveLocale } from "@/i18n/config"
import { LocaleSwitcher } from "@/components/locale-switcher"
import { useLocaleStore } from "@/stores/locale-store"

vi.mock("next/navigation", () => ({ usePathname: () => "/", useRouter: () => ({ push: vi.fn() }) }))

beforeAll(() => {
  // Radix menus use pointer capture and scrolling, which jsdom lacks.
  Element.prototype.scrollIntoView ??= () => {}
  Element.prototype.hasPointerCapture ??= () => false
  Element.prototype.releasePointerCapture ??= () => {}
})

afterEach(() => {
  cleanup()
  document.cookie = `${LOCALE_COOKIE}=; path=/; max-age=0`
})

function Probe() {
  const t = useTranslations("nav")
  return <p>{t("catalog")}</p>
}

async function choose(language: string) {
  const trigger = screen.getByRole("button", { name: /language|idioma/i })
  await act(async () => {
    fireEvent.pointerDown(trigger, { button: 0, ctrlKey: false, pointerType: "mouse" })
  })
  await act(async () => {
    fireEvent.click(await screen.findByRole("menuitemradio", { name: language }))
  })
}

describe("locale", () => {
  it("accepts only the languages the portal has", () => {
    expect(resolveLocale("pt-BR")).toBe("pt-BR")
    expect(resolveLocale("en")).toBe("en")
    expect(resolveLocale("fr")).toBe("en")
    expect(resolveLocale("")).toBe("en")
    expect(resolveLocale(undefined)).toBe("en")
  })

  it("starts in the language the server read from the cookie", () => {
    render(<Probe />, { locale: "pt-BR" })
    expect(screen.getByText("Catálogo de APIs")).toBeTruthy()
    expect(document.documentElement.lang).toBe("pt-BR")
  })

  it("switches language, remembers it in a cookie and updates the page", async () => {
    render(
      <>
        <LocaleSwitcher />
        <Probe />
      </>,
    )
    expect(screen.getByText("API Catalog")).toBeTruthy()
    await choose("Português (Brasil)")
    expect(screen.getByText("Catálogo de APIs")).toBeTruthy()
    expect(useLocaleStore.getState().locale).toBe("pt-BR")
    expect(document.cookie).toContain(`${LOCALE_COOKIE}=pt-BR`)
    expect(document.documentElement.lang).toBe("pt-BR")
    expect(document.title).toBe("Portal do Desenvolvedor FuseOne")
    expect(document.head.querySelector('meta[name="description"]')?.getAttribute("content")).toMatch(/^Descubra APIs/)

    await choose("English")
    expect(screen.getByText("API Catalog")).toBeTruthy()
    expect(document.cookie).toContain(`${LOCALE_COOKIE}=en`)
    expect(document.title).toBe("FuseOne Developer Portal")
    expect(document.head.querySelector('meta[name="description"]')?.getAttribute("content")).toMatch(/^Discover,/)
  })

  it("marks the current language in the menu", async () => {
    render(<LocaleSwitcher />, { locale: "pt-BR" })
    const trigger = screen.getByRole("button", { name: "Idioma" })
    await act(async () => {
      fireEvent.pointerDown(trigger, { button: 0, ctrlKey: false, pointerType: "mouse" })
    })
    const current = await screen.findByRole("menuitemradio", { name: "Português (Brasil)" })
    expect(current.getAttribute("aria-checked")).toBe("true")
  })
})
