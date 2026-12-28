// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { Badge } from "@/components/ui/badge"
import { ScrollArea } from "@/components/ui/scroll-area"
import { TriangleAlert } from "lucide-react"
import type { CustomEditorProps } from "../flow/plugin-config-panel"

/** A body-transformer template: as older editors saved it (text) or as the plugin holds it. */
export function legacyTemplate(side: unknown): string {
  if (typeof side === "string") return side
  if (!side || typeof side !== "object") return ""
  const { template, template_is_base64: base64 } = side as { template?: unknown; template_is_base64?: unknown }
  if (typeof template !== "string") return ""
  if (base64 !== true) return template
  try {
    return new TextDecoder().decode(Uint8Array.from(atob(template), (c) => c.charCodeAt(0)))
  } catch {
    return template
  }
}

export const BODY_TRANSFORMER_TO_SOAP = [
  { lua: "{* _body.field *}", soap: "${$.field} in the rest-to-soap envelope" },
  { lua: "{% for key, val in pairs(_body) do %}", soap: "one element per field: <field>${$.field}</field>" },
  { lua: "{* _body.field or \"x\" *}", soap: "${$.field ?? x}" },
  { lua: "ngx.var / ctx values", soap: "$arg_id, $http_x_name, ${ctx_name}" },
  { lua: "response template over _body[\"soap:Envelope\"]", soap: "xml-json with unwrap_envelope" },
]

/**
 * A body-transformer policy, read-only: the API Gateway runs no Lua
 * templates, so it can only be read, replaced by rest-to-soap and xml-json,
 * and removed.
 */
export default function LegacyBodyTransformerEditor({ config, policyName }: CustomEditorProps) {
  const sides = [
    { label: "Request", template: legacyTemplate(config.request) },
    { label: "Response", template: legacyTemplate(config.response) },
  ].filter((s) => s.template)

  return (
    <div className="flex flex-col h-full">
      <div role="alert" className="flex items-start gap-2 px-3 py-2 border-b text-xs text-amber-600 dark:text-amber-400">
        <TriangleAlert className="h-3.5 w-3.5 mt-0.5 shrink-0" />
        <span>
          The API Gateway does not run Lua templates: a route with {policyName} answers 503, and an API whose flows
          enable it cannot be deployed. Replace it with a <strong>rest-to-soap</strong> policy for the request and an{" "}
          <strong>xml-json</strong> policy for the answer, then remove this one.
        </span>
      </div>

      <ScrollArea className="flex-1">
        <div className="p-3 space-y-3">
          {sides.length === 0 ? (
            <p className="text-xs text-muted-foreground">This policy has no template.</p>
          ) : (
            sides.map((s) => (
              <div key={s.label} className="space-y-1">
                <Badge variant="outline" className="text-[10px]">{s.label}</Badge>
                <pre className="rounded-md bg-muted p-3 text-xs font-mono whitespace-pre-wrap break-words">{s.template}</pre>
              </div>
            ))
          )}

          <div>
            <h4 className="text-xs font-semibold mb-2">From body-transformer to rest-to-soap and xml-json</h4>
            <table className="w-full text-[11px]">
              <thead>
                <tr className="text-left text-muted-foreground">
                  <th className="py-1 pr-2 font-medium">body-transformer</th>
                  <th className="py-1 font-medium">rest-to-soap / xml-json</th>
                </tr>
              </thead>
              <tbody>
                {BODY_TRANSFORMER_TO_SOAP.map((m) => (
                  <tr key={m.lua} className="border-t align-top">
                    <td className="py-1 pr-2 font-mono">{m.lua}</td>
                    <td className="py-1 font-mono">{m.soap}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </div>
      </ScrollArea>
    </div>
  )
}
