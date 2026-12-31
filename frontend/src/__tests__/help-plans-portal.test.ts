// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from "vitest"
import en from "@/i18n/messages/en.json"
import ptBR from "@/i18n/messages/pt-BR.json"
import { findArticleBySlug } from "@/lib/docs"
import { portalDesenvolvedorCategory } from "@/lib/docs/11-portal-desenvolvedor"
import { plansCategory } from "@/lib/docs/21-plans"
import { PLUGIN_FORM_REGISTRY } from "@/lib/plugin-forms"

const text = (category: { articles: { content: { body: string; title: string }[] }[] }) =>
  category.articles.flatMap((a) => a.content.map((s) => `${s.title}\n${s.body}`)).join("\n")

const portal = text(portalDesenvolvedorCategory)
const plans = text(plansCategory)

describe("console help: the developer portal", () => {
  it.each([
    ["automatic approval", /aprovada automaticamente/i],
    ["developers cancelling", /Cancelar uma subscrição/i],
    ["developers switching plans", /Alterar o plano de uso/i],
    ["subscriptions gating every call", /Sem subscrição, a aplicação não tem permissão/i],
    ["applications created in the portal", /Nova Aplicação/i],
    ["a usage dashboard", /Dashboard de Uso do Consumidor/i],
    ["visibility levels", /\*\*Restrita\*\*/],
    ["registration modes", /Registro por convite/i],
    ["an e-mail verification", /e-mail de verificação/i],
    ["an X-API-Key header", /X-API-Key/],
  ])("does not promise %s", (_, claim) => {
    expect(portal).not.toMatch(claim)
  })

  it.each([
    ["manual approval", /aprovação é manual/i],
    ["the apikey header", /`apikey`/],
    ["the two portal permissions", /portal:subscribe/],
    ["the key shown once", /uma única vez/i],
    ["how a developer changes plans", /revoga/i],
  ])("tells %s", (_, fact) => {
    expect(portal).toMatch(fact)
  })
})

describe("console help: plans", () => {
  it("does not run the plan's policies before the route's", () => {
    expect(plans).not.toMatch(/aplicadas \*\*antes\*\* das políticas individuais/)
    expect(plans).not.toMatch(/2\. Políticas do \*\*plano\*\*/)
  })

  it("tells the consumer's settings win over the plan's, and the plan's over the route's", () => {
    expect(plans).toMatch(/consumidor[\s\S]*prevalece[\s\S]*plano[\s\S]*rota/i)
  })

  it("tells whose requests a limit counts", () => {
    expect(plans).toMatch(/remote_addr/)
    expect(plans).toMatch(/consumer_name/)
    expect(plans).not.toMatch(/as 3 juntas não podem exceder/)
  })

  it("tells a plan with members cannot be deleted", () => {
    expect(plans).toMatch(/não pode ser excluído enquanto/i)
  })

  it("does not promise an immediate change of plan", () => {
    expect(plans).not.toMatch(/novos limites passam a valer instantaneamente/)
  })

  it("is still found by its slugs", () => {
    expect(findArticleBySlug("visao-geral-planos")).not.toBeNull()
    expect(findArticleBySlug("self-service")).not.toBeNull()
  })
})

describe("console: deleting a plan", () => {
  it.each([
    ["en", en.plans.deleteDialog, /unassigned/i],
    ["pt-BR", ptBR.plans.deleteDialog, /desvinculados/i],
  ])("does not promise to unassign the members (%s)", (_, dialog, wrong) => {
    expect(dialog.description).not.toMatch(wrong)
    expect(JSON.stringify(dialog)).toMatch(/\{count/)
  })
})

describe("console: limit plugin forms", () => {
  const fields = (plugin: string) => PLUGIN_FORM_REGISTRY[plugin].groups.flatMap((g) => g.fields)

  it.each(["limit-req", "limit-conn"])("%s offers the local policy alone, as the gateway", (plugin) => {
    const policy = fields(plugin).find((f) => f.key === "policy")
    expect(policy?.options?.map((o) => o.value)).toEqual(["local"])
    expect(fields(plugin).some((f) => f.key.startsWith("redis"))).toBe(false)
  })

  it.each(["limit-req", "limit-conn", "limit-count"])("%s tells whose requests its key counts", (plugin) => {
    const key = fields(plugin).find((f) => f.key === "key")
    expect(key?.description).toMatch(/remote_addr/)
    expect(key?.description).toMatch(/consumer_name/)
    expect(key?.description).not.toMatch(/NGINX/)
  })
})

describe("console help follows the portal screens and the gateway", () => {
  it("marks the name as required on the registration form", () => {
    expect(portal).toMatch(/\| Nome completo \| Obrigatório[^|]*255/)
  })

  it("distinguishes approval from provisioning a portal consumer", () => {
    expect(portal).toMatch(/ao gerar a chave[^.]*consumer/i)
    expect(portal).not.toContain("Cada assinatura aprovada tem uma chave própria")
    expect(plans).toMatch(/assinatura do portal[\s\S]*gerar a chave/i)
  })

  it("includes authentication by global rules and pre flows", () => {
    expect(plans).toMatch(/regra global/i)
    expect(plans).toMatch(/fluxo.*`pre`/i)
    expect(plans).not.toContain("Uma rota sem plugin de autenticação não identifica")
  })

  it("uses the portal's wording for unspecified limits", () => {
    expect(plans).toMatch(/não informado/i)
    expect(plans).toMatch(/não informada/i)
  })
})
