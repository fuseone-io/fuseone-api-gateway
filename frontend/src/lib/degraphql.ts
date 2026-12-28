// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

// degraphql's configuration as the API Gateway reads it: `query`,
// `variables` (names that are both the REST argument or body field and the
// GraphQL variable), `operation_name` and `max_req_body_size`.

export interface DegraphqlTemplate {
  name: string
  query: string
  variables: string[]
}

export const DEGRAPHQL_TEMPLATES: DegraphqlTemplate[] = [
  {
    name: "Buscar por ID (GET)",
    query: `query($id: ID!) {
  resource(id: $id) {
    id
    name
  }
}`,
    variables: ["id"],
  },
  {
    name: "Listar com filtro (GET)",
    query: `query($filter: String) {
  resources(filter: $filter) {
    id
    name
  }
}`,
    variables: ["filter"],
  },
  {
    name: "Criar (POST JSON)",
    query: `mutation($input: CreateResourceInput!) {
  createResource(input: $input) {
    id
  }
}`,
    variables: ["input"],
  },
  {
    name: "Paginar (POST JSON)",
    query: `query($first: Int, $after: String) {
  resources(first: $first, after: $after) {
    id
    name
  }
}`,
    variables: ["first", "after"],
  },
]

/** The variables the query's operations declare (`$name:`), in order, once each. */
export function declaredVariables(query: string): string[] {
  // Dollar signs and colons in example text are not declarations.
  // Leave whitespace in place of comments between tokens.
  const code = query.replace(/"""(?:\\"""|(?!""")[\s\S])*"""|"(?:\\.|[^"\\\r\n])*"|#[^\r\n]*/g, " ")
  const names = [...code.matchAll(/\$([_A-Za-z][_0-9A-Za-z]*)\s*:/g)].map((m) => m[1])
  return [...new Set(names)]
}

type Patch = { query?: string; variables?: string[]; operation_name?: string }

/**
 * `config` with `patch` applied: empty variables and operation name left
 * out (the gateway refuses them), the older editor's `_variable_mappings`
 * dropped, every other field kept.
 */
export function withDegraphql(config: Record<string, unknown>, patch: Patch): Record<string, unknown> {
  const next: Record<string, unknown> = { ...config, ...patch }
  delete next._variable_mappings
  const variables = (next.variables as string[] | undefined)?.map((v) => v.trim()).filter(Boolean) ?? []
  if (variables.length > 0) next.variables = [...new Set(variables)]
  else delete next.variables
  const name = typeof next.operation_name === "string" ? next.operation_name.trim() : ""
  if (name) next.operation_name = name
  else delete next.operation_name
  return next
}

interface Mapping {
  rest_param?: string
  graphql_var?: string
}

/** Mappings of the older editor whose REST name differed from the GraphQL one. */
export function renamedMappings(config: Record<string, unknown>): Mapping[] {
  const mappings = Array.isArray(config._variable_mappings) ? (config._variable_mappings as Mapping[]) : []
  return mappings.filter((m) => m.rest_param && m.graphql_var && m.rest_param !== m.graphql_var)
}
