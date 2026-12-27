// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { useState } from "react"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Badge } from "@/components/ui/badge"
import { Separator } from "@/components/ui/separator"
import { ScrollArea } from "@/components/ui/scroll-area"
import { ArrowLeftRight, Copy, Plus, TriangleAlert, Wand2, X } from "lucide-react"
import type { CustomEditorProps } from "../flow/plugin-config-panel"
import { DEGRAPHQL_TEMPLATES, declaredVariables, renamedMappings, withDegraphql } from "@/lib/degraphql"

const QUERY_LIMIT = 1024

export default function DeGraphQLEditor({ config, onChange, readOnly }: CustomEditorProps) {
  const query = typeof config.query === "string" ? config.query : ""
  const variables = Array.isArray(config.variables) ? (config.variables as string[]) : []
  const operationName = typeof config.operation_name === "string" ? config.operation_name : ""
  const renamed = renamedMappings(config)
  const [newVariable, setNewVariable] = useState("")

  const update = (patch: Parameters<typeof withDegraphql>[1]) => onChange(withDegraphql(config, patch))
  const addVariable = () => {
    if (!newVariable.trim()) return
    update({ variables: [...variables, newVariable] })
    setNewVariable("")
  }
  const length = [...query].length

  return (
    <ScrollArea className="flex-1">
      <div className="p-4 space-y-4">
        <div className="flex items-center gap-2">
          <ArrowLeftRight className="h-4 w-4 text-pink-500" />
          <span className="text-sm font-semibold">REST-to-GraphQL Converter</span>
          <Badge variant="secondary" className="text-[9px]">degraphql</Badge>
        </div>

        <div className="space-y-1 text-xs text-muted-foreground">
          <p>
            O API Gateway envia ao upstream o query abaixo no lugar da requisicao REST. Cada variavel listada tem o
            mesmo nome no REST e no GraphQL.
          </p>
          <ul className="list-disc pl-4 space-y-0.5">
            <li>
              GET: o upstream recebe um GET com os parametros query, operationName e variables. Os valores vem da query
              string como texto: servem para ID e String, nao para Int, Float ou Boolean (use POST). Um parametro
              repetido vira lista.
            </li>
            <li>
              POST: o corpo vira o JSON {"{query, operationName, variables}"}, com os valores do corpo JSON enviado, nos
              seus tipos.
            </li>
            <li>Os parametros de caminho (/users/:id) nao sao lidos. Outros metodos recebem 405.</li>
          </ul>
        </div>

        {renamed.length > 0 && (
          <p className="flex items-start gap-1.5 rounded-md border border-amber-500/40 bg-amber-500/10 p-2 text-[11px] text-amber-700 dark:text-amber-400">
            <TriangleAlert className="h-3.5 w-3.5 shrink-0 mt-px" />
            <span>
              Esta configuracao renomeava parametros ({renamed.map((m) => `${m.rest_param} -> ${m.graphql_var}`).join(", ")}),
              o que o plugin nao faz: revise o query e as variaveis.
            </span>
          </p>
        )}

        {!readOnly && (
          <div className="space-y-1.5">
            <Label className="text-[10px] uppercase tracking-wider text-muted-foreground font-semibold">Templates</Label>
            <div className="flex flex-wrap gap-1.5">
              {DEGRAPHQL_TEMPLATES.map((tpl) => (
                <button
                  key={tpl.name}
                  type="button"
                  onClick={() => update({ query: tpl.query, variables: tpl.variables, operation_name: "" })}
                  className="px-2 py-1 rounded-md text-[11px] font-medium border bg-muted/50 text-muted-foreground hover:border-primary/40 hover:text-foreground transition-colors"
                >
                  <Copy className="h-3 w-3 inline mr-1" />
                  {tpl.name}
                </button>
              ))}
            </div>
          </div>
        )}

        <Separator />

        <div className="space-y-1.5">
          <div className="flex items-center justify-between">
            <Label className="text-[10px] uppercase tracking-wider text-muted-foreground font-semibold">GraphQL Query</Label>
            <span className={`text-[10px] ${length > QUERY_LIMIT ? "text-destructive" : "text-muted-foreground"}`}>
              {length}/{QUERY_LIMIT}
            </span>
          </div>
          <textarea
            value={query}
            onChange={(e) => update({ query: e.target.value })}
            disabled={readOnly}
            placeholder={`query($id: ID!) {\n  user(id: $id) {\n    id\n    name\n  }\n}`}
            className="w-full min-h-[200px] rounded-md border bg-muted/30 px-3 py-2 text-sm font-mono resize-y focus:outline-none focus:ring-2 focus:ring-ring disabled:opacity-50"
            spellCheck={false}
          />
        </div>

        <div className="space-y-1.5">
          <Label className="text-[10px] uppercase tracking-wider text-muted-foreground font-semibold">Operation Name</Label>
          <Input
            value={operationName}
            onChange={(e) => update({ operation_name: e.target.value })}
            disabled={readOnly}
            placeholder="GetUser"
            className="h-8 text-xs font-mono"
          />
          <p className="text-[10px] text-muted-foreground">
            Obrigatorio quando o query tem mais de uma definicao (operacoes ou fragments).
          </p>
        </div>

        <Separator />

        <div className="space-y-2">
          <div className="flex items-center justify-between">
            <Label className="text-[10px] uppercase tracking-wider text-muted-foreground font-semibold">Variaveis</Label>
            {!readOnly && query && (
              <Button
                variant="ghost"
                size="sm"
                className="h-6 text-[10px]"
                onClick={() => update({ variables: declaredVariables(query) })}
              >
                <Wand2 className="h-3 w-3 mr-1" />
                Detectar no query
              </Button>
            )}
          </div>
          {variables.length === 0 ? (
            <div className="text-center py-3 text-xs text-muted-foreground border border-dashed rounded-md">
              Sem variaveis: o query segue sem elas.
            </div>
          ) : (
            <div className="flex flex-wrap gap-1.5">
              {variables.map((v) => (
                <Badge key={v} variant="outline" className="gap-1 font-mono text-[11px]">
                  {v}
                  {!readOnly && (
                    <button
                      type="button"
                      aria-label={`Remover ${v}`}
                      onClick={() => update({ variables: variables.filter((x) => x !== v) })}
                    >
                      <X className="h-3 w-3" />
                    </button>
                  )}
                </Badge>
              ))}
            </div>
          )}
          {!readOnly && (
            <div className="flex gap-2">
              <Input
                value={newVariable}
                onChange={(e) => setNewVariable(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter") {
                    e.preventDefault()
                    addVariable()
                  }
                }}
                placeholder="nome da variavel"
                className="h-7 text-xs font-mono"
              />
              <Button variant="outline" size="sm" className="h-7" aria-label="Adicionar variavel" onClick={addVariable}>
                <Plus className="h-3 w-3" />
              </Button>
            </div>
          )}
        </div>
      </div>
    </ScrollArea>
  )
}
