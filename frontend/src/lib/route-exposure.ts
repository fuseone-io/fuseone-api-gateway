// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// What a route exposes beyond its own operation: the gateway forwards only
// what routes map, so a wildcard or a route without methods maps more than it
// may seem.

export type RouteExposureKind = "everything" | "wildcard" | "any-method"

export interface RouteExposureWarning {
  kind: RouteExposureKind
  message: string
}

export function routeExposureWarnings(entrypoint: {
  uri: string
  methods: string[]
}): RouteExposureWarning[] {
  const uri = entrypoint.uri.trim()
  const warnings: RouteExposureWarning[] = []
  if (uri === "" || uri === "/" || uri === "/*") {
    warnings.push({
      kind: "everything",
      message: "Esta rota encaminha qualquer caminho ao upstream. Prefira caminhos exatos por operação.",
    })
  } else if (uri.includes("*")) {
    const prefix = uri.slice(0, uri.indexOf("*"))
    warnings.push({
      kind: "wildcard",
      message: `Qualquer caminho abaixo de ${prefix} chega ao upstream. Use caminhos exatos (com :parametro) para expor só o que foi mapeado.`,
    })
  }
  if (entrypoint.methods.length === 0) {
    warnings.push({
      kind: "any-method",
      message: "Sem métodos definidos, a rota aceita qualquer método HTTP (inclusive DELETE e PUT).",
    })
  }
  return warnings
}
