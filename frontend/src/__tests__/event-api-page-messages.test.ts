// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from "node:fs"
import { join } from "node:path"
import { describe, expect, it } from "vitest"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"

// A key missing from the messages renders as the key itself, such as
// "eventApis.produce", in the console.
const source = readFileSync(join(__dirname, "../app/(dashboard)/events/event-apis/[id]/page.tsx"), "utf8")

function used(): string[] {
  const keys: string[] = []
  // The page's translators; the webhook form below it has its own `t`.
  const [page, form, ...rest] = source.split('const t = useTranslations("eventApis.webhookForm")')
  if (form === undefined || rest.length > 0) throw new Error("the webhook form's translator moved: update this test")
  const scan = (text: string, ns: Record<string, string>) => {
    for (const m of text.matchAll(/\b(t|tf|tp|tc)\("([\w.]+)"/g)) keys.push(`${ns[m[1]]}.${m[2]}`)
  }
  scan(page, { t: "eventApis", tf: "eventApis.form", tp: "eventApis.policies", tc: "common" })
  scan(form, { t: "eventApis.webhookForm", tc: "common" })
  return [...new Set(keys)]
}

function has(messages: unknown, key: string): boolean {
  let node = messages
  for (const part of key.split(".")) {
    if (!node || typeof node !== "object" || !(part in node)) return false
    node = (node as Record<string, unknown>)[part]
  }
  return typeof node === "string"
}

describe.each([
  ["en", en],
  ["pt-BR", ptBR],
])("Event API page, %s", (_, messages) => {
  it("has every message it shows", () => {
    expect(used().filter((key) => !has(messages, key))).toEqual([])
  })

  it("names yes and no in the language", () => {
    expect(source).not.toMatch(/>(Yes|No)</)
  })
})
