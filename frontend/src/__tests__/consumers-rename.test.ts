// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"

// Every string under a namespace, with its path.
function strings(o: unknown, path = ""): [string, string][] {
  if (typeof o === "string") return [[path, o]]
  if (o && typeof o === "object") {
    return Object.entries(o).flatMap(([k, v]) => strings(v, path ? `${path}.${k}` : k))
  }
  return []
}

// What a consumer of the gateway was called before plans: an application.
const legacyNames = {
  en: /\bapplications?\b/i,
  "pt-BR": /\baplica(ção|ções)\b/i,
}

describe("console: the legacy model is called Consumers", () => {
  it("names the legacy pages and their navigation Consumers", () => {
    expect(en.sidebar.applications).toBe("Consumers (legacy)")
    expect(ptBR.sidebar.applications).toBe("Consumers (legado)")
    expect(en.applications.title).toBe("Consumers")
    expect(ptBR.applications.title).toBe("Consumers")
    expect(en.breadcrumb.applications).toBe("Consumers")
    expect(ptBR.breadcrumb.applications).toBe("Consumers")
  })

  it("keeps Applications for the plans model", () => {
    expect(en.sidebar.planApplications).toBe("Applications")
    expect(ptBR.sidebar.planApplications).toBe("Aplicações")
    expect(en.sidebar.plans).toBe("Plans (legacy)")
    expect(ptBR.sidebar.plans).toBe("Planos (legado)")
  })

  it("no longer calls a consumer an application in the legacy pages", () => {
    const namespaces = (m: typeof en) => ({
      applications: m.applications,
      plans: m.plans,
      subscriptions: m.apis.detail.subscriptions,
      subscribers: m.apis.detail.subscribersDescription,
    })
    for (const [lang, messages] of [["en", en], ["pt-BR", ptBR]] as const) {
      const found = strings(namespaces(messages as typeof en)).filter(([, s]) => legacyNames[lang].test(s))
      expect(found, lang).toEqual([])
    }
  })
})
