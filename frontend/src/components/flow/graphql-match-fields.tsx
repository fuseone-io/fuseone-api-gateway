// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useState } from "react"
import { TriangleAlert } from "lucide-react"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { parseRootFields, withGraphQL, type GraphQLMatch } from "@/lib/graphql-match"

interface GraphQLMatchFieldsProps {
  value: GraphQLMatch | undefined
  onChange: (next: GraphQLMatch | undefined) => void
  readOnly?: boolean
}

const sameFields = (a: string[], b: string[]) => a.length === b.length && a.every((f, i) => f === b[i])

/** A flow's GraphQL filter: operation kind, operation name and root fields. */
export function GraphQLMatchFields({ value, onChange, readOnly = false }: GraphQLMatchFieldsProps) {
  const fields = value?.root_fields ?? []
  // the text as typed, so a separator can be typed before the next field
  const [draft, setDraft] = useState(fields.join(", "))
  const shown = sameFields(parseRootFields(draft), fields) ? draft : fields.join(", ")

  return (
    <div className="space-y-1.5">
      <Label className="text-[10px] uppercase tracking-wider text-muted-foreground font-semibold">
        GraphQL Matching
      </Label>
      <p className="text-[10px] text-muted-foreground">
        Filtre requisicoes GraphQL por tipo de operacao, nome da operacao ou root fields. Um flow com filtro e
        avaliado antes dos flows sem filtro no mesmo caminho; o que ele nao aceita segue para eles.
      </p>
      <div className="grid grid-cols-3 gap-2">
        <div className="space-y-1">
          <Label className="text-[10px] text-muted-foreground">Operation</Label>
          <Select
            value={value?.operation || "_none"}
            onValueChange={(v) =>
              onChange(withGraphQL(value, { operation: v === "_none" ? undefined : (v as "query" | "mutation") }))
            }
            disabled={readOnly}
          >
            <SelectTrigger className="h-8 text-xs">
              <SelectValue placeholder="Any" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="_none">Any</SelectItem>
              <SelectItem value="query">Query</SelectItem>
              <SelectItem value="mutation">Mutation</SelectItem>
            </SelectContent>
          </Select>
        </div>
        <div className="space-y-1">
          <Label className="text-[10px] text-muted-foreground">Operation Name</Label>
          <Input
            value={value?.name || ""}
            onChange={(e) => onChange(withGraphQL(value, { name: e.target.value.trim() }))}
            disabled={readOnly}
            placeholder="e.g. GetUser"
            className="h-8 text-xs font-mono"
          />
        </div>
        <div className="space-y-1">
          <Label className="text-[10px] text-muted-foreground">Root Fields</Label>
          <Input
            value={shown}
            onChange={(e) => {
              setDraft(e.target.value)
              onChange(withGraphQL(value, { root_fields: parseRootFields(e.target.value) }))
            }}
            disabled={readOnly}
            placeholder="user, posts"
            className="h-8 text-xs font-mono"
          />
        </div>
      </div>
      <p className="text-[10px] text-muted-foreground">
        Root fields: a operacao so e aceita se todos os root fields que ela seleciona estiverem na lista. A operacao
        vem dos parametros de um GET ou do corpo JSON ou application/graphql de um POST (ate 1 MiB); com varias
        operacoes, a escolhida pelo operationName. Requisicoes ambiguas nao sao aceitas pelo filtro.
      </p>
      {value?.operation === "subscription" && (
        <p className="flex items-start gap-1.5 rounded-md border border-amber-500/40 bg-amber-500/10 p-2 text-[11px] text-amber-700 dark:text-amber-400">
          <TriangleAlert className="h-3.5 w-3.5 shrink-0 mt-px" />
          Subscriptions nao sao filtradas: o deploy recusa este flow. Escolha Query, Mutation ou Any.
        </p>
      )}
    </div>
  )
}
