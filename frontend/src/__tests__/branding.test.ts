// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import { PLUGIN_DOCS } from "@/lib/plugin-docs"
import { PLUGIN_FORM_REGISTRY } from "@/lib/plugin-forms"
import { getAllArticles } from "@/lib/docs"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"

// Users see "API Gateway", never the engine's name. Technical names that
// keep it are allowed: environment variables (APISIX_ADMIN_URL) and the
// Apisix-Cache-* headers (another case).
const ENGINE = /APISIX(?!_[A-Z])/

function strings(value: unknown, path: string, out: [string, string][] = []): [string, string][] {
  if (typeof value === "string") out.push([path, value])
  else if (Array.isArray(value)) value.forEach((v, i) => strings(v, `${path}[${i}]`, out))
  else if (value && typeof value === "object")
    for (const [k, v] of Object.entries(value)) strings(v, `${path}.${k}`, out)
  return out
}

describe("text the console shows", () => {
  const sources: Record<string, unknown> = {
    plugin_docs: PLUGIN_DOCS,
    plugin_forms: PLUGIN_FORM_REGISTRY,
    articles: getAllArticles(),
    en,
    "pt-BR": ptBR,
  }
  for (const [name, source] of Object.entries(sources)) {
    it(`does not name the engine: ${name}`, () => {
      const found = strings(source, name)
        .filter(([, s]) => ENGINE.test(s))
        .map(([p, s]) => `${p}: ${s.match(/.{0,40}APISIX.{0,40}/)?.[0]}`)
      expect(found).toEqual([])
    })
  }
})
