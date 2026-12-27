// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

import type { ApiFlow } from "@/types/api"

/** A flow entrypoint's GraphQL filter. */
export type GraphQLMatch = NonNullable<ApiFlow["entrypoint"]["graphql"]>

/**
 * The route vars of a filter, as the backend publishes them: the operation
 * kind, its name, and every root field the operation selects in the list.
 */
export function graphqlVars(graphql?: GraphQLMatch): unknown[][] {
  if (!graphql) return []
  const vars: unknown[][] = []
  if (graphql.operation) vars.push(["graphql_operation", "==", graphql.operation])
  if (graphql.name) vars.push(["graphql_name", "==", graphql.name])
  if (graphql.root_fields && graphql.root_fields.length > 0) {
    vars.push(["graphql_root_fields", "in", [...graphql.root_fields]])
  }
  return vars
}

/** The filter route vars stand for, `has` conditions of older routes included. */
export function graphqlFromVars(vars?: unknown[][]): GraphQLMatch | undefined {
  if (!Array.isArray(vars)) return undefined
  const graphql: GraphQLMatch = {}
  for (const v of vars) {
    if (!Array.isArray(v) || v.length !== 3) continue
    const [field, op, value] = v as [unknown, unknown, unknown]
    if (field === "graphql_operation" && op === "==" && typeof value === "string") {
      graphql.operation = value as GraphQLMatch["operation"]
    } else if (field === "graphql_name" && op === "==" && typeof value === "string") {
      graphql.name = value
    } else if (field === "graphql_root_fields" && op === "in" && Array.isArray(value)) {
      graphql.root_fields = value.filter((f): f is string => typeof f === "string")
    } else if (field === "graphql_root_fields" && op === "has" && typeof value === "string") {
      graphql.root_fields = [...(graphql.root_fields ?? []), value]
    }
  }
  return withGraphQL(undefined, graphql)
}

/** `current` with `patch` applied: cleared parts dropped, `undefined` once empty. */
export function withGraphQL(
  current: GraphQLMatch | undefined,
  patch: Partial<GraphQLMatch>,
): GraphQLMatch | undefined {
  const next: GraphQLMatch = { ...current, ...patch }
  if (!next.operation) delete next.operation
  if (!next.name) delete next.name
  if (!next.root_fields || next.root_fields.length === 0) delete next.root_fields
  return Object.keys(next).length > 0 ? next : undefined
}

/** Root field names typed in one field, separated by commas or spaces. */
export function parseRootFields(text: string): string[] {
  return text.split(/[\s,]+/).filter(Boolean)
}
