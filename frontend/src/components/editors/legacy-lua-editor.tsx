// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

"use client"

import { Badge } from "@/components/ui/badge"
import { ScrollArea } from "@/components/ui/scroll-area"
import { TriangleAlert } from "lucide-react"
import { LUA_TO_SCRIPT } from "@/lib/script-library"
import type { CustomEditorProps } from "../flow/plugin-config-panel"

function functionsOf(config: Record<string, unknown>): string[] {
  const functions = config.functions
  if (!Array.isArray(functions)) return []
  return functions.map((f) => (typeof f === "string" ? f : JSON.stringify(f)))
}

/**
 * A serverless-* policy, read-only: the API Gateway runs no Lua, so its
 * function can only be read, ported to the script plugin and removed.
 */
export default function LegacyLuaEditor({ config, policyName }: CustomEditorProps) {
  const functions = functionsOf(config)
  const phase = typeof config.phase === "string" ? config.phase : "access"

  return (
    <div className="flex flex-col h-full">
      <div role="alert" className="flex items-start gap-2 px-3 py-2 border-b text-xs text-amber-600 dark:text-amber-400">
        <TriangleAlert className="h-3.5 w-3.5 mt-0.5 shrink-0" />
        <span>
          The API Gateway does not run Lua: a route with {policyName} answers 503, and an API whose flows enable it
          cannot be deployed. Port the function to a <strong>script</strong> policy in JavaScript using the phase
          mapping below, then remove this one.
        </span>
      </div>

      <ScrollArea className="flex-1">
        <div className="p-3 space-y-3">
          <div className="flex items-center gap-2">
            <span className="text-xs font-medium">Lua function</span>
            <Badge variant="outline" className="text-[10px]">{phase}</Badge>
          </div>
          {functions.length === 0 ? (
            <p className="text-xs text-muted-foreground">This policy has no function.</p>
          ) : (
            functions.map((code, i) => (
              <pre key={i} className="rounded-md bg-muted p-3 text-xs font-mono whitespace-pre-wrap break-words">
                {code}
              </pre>
            ))
          )}

          <div>
            <h4 className="text-xs font-semibold mb-2">From Lua to the script plugin</h4>
            <table className="w-full text-[11px]">
              <thead>
                <tr className="text-left text-muted-foreground">
                  <th className="py-1 pr-2 font-medium">Lua</th>
                  <th className="py-1 font-medium">script</th>
                </tr>
              </thead>
              <tbody>
                {LUA_TO_SCRIPT.map((m) => (
                  <tr key={m.lua} className="border-t align-top">
                    <td className="py-1 pr-2 font-mono">{m.lua}</td>
                    <td className="py-1 font-mono">{m.script}</td>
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
