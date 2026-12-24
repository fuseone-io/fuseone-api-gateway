// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { createTranslator, IntlErrorCode } from "next-intl"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"

// A message next-intl cannot parse (a stray "{", an unclosed "<tag>") renders
// as its key, such as "waf.explanation", instead of the text.
function keys(value: unknown, path: string[] = [], out: string[] = []): string[] {
  if (typeof value === "string") out.push(path.join("."))
  else if (value && typeof value === "object" && !Array.isArray(value))
    for (const [k, v] of Object.entries(value)) keys(v, [...path, k], out)
  return out
}

describe.each([
  ["en", en],
  ["pt-BR", ptBR],
])("%s messages", (locale, messages) => {
  it("all parse", () => {
    const broken: string[] = []
    const t = createTranslator({
      locale,
      messages,
      onError: (e) => {
        if (e.code === IntlErrorCode.INVALID_MESSAGE) broken.push(e.message)
      },
      getMessageFallback: ({ key }) => key,
    })
    for (const key of keys(messages)) {
      try {
        // eslint-disable-next-line @typescript-eslint/no-explicit-any
        ;(t as any)(key)
      } catch {
        // missing values for placeholders are not what this test looks for
      }
    }
    expect(broken).toEqual([])
  })
})
